package sessionhost

// session.transcript: a session's file from any offset, then what is added
// to it, with the message being written sent between whole lines.

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemon"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/transcript"
	"github.com/jwstover/tend/internal/wire"
)

// partialEvery is the least time between two sendings of a message being
// written to one stream.
const partialEvery = 100 * time.Millisecond

func (h *Host) sessionTranscript(ctx context.Context, call *daemon.Call) (any, error) {
	p, err := decode[api.SessionTranscriptParams](call.Params)
	if err != nil {
		return nil, err
	}
	sess, err := ours(ctx, h.store, p.SessionID)
	if err != nil {
		return nil, err
	}
	if p.Offset < 0 {
		return nil, wire.Errorf(api.ErrInvalid, "offset %d is negative", p.Offset)
	}
	return call.OpenSource(&follow{h: h, session: sess.ID, offset: p.Offset})
}

// follow is one stream of a transcript. Read is called by one goroutine at a
// time; Close may be called while it runs.
type follow struct {
	h       *Host
	session int64
	offset  int64 // of the file, sent so far

	// midLine says the last byte of the file sent does not end a line, and
	// nothing may be put after it. It is unknown until checked.
	midLine, checked bool
	rest             []byte // of an unsaved line being sent
	sent             string // the last unsaved text sent
	sentAt           time.Time

	mu     sync.Mutex
	file   *os.File
	closed bool
}

func (f *follow) Read(p []byte) (n int, done bool, err error) {
	if len(f.rest) > 0 {
		n = copy(p, f.rest)
		f.rest = f.rest[n:]
		return n, false, nil
	}
	ctx := f.h.ctx
	st, err := f.h.store.SessionTranscript(ctx, f.session)
	if errors.Is(err, task.ErrSessionNotFound) {
		return 0, true, nil
	}
	if err != nil {
		return 0, false, err
	}
	// No more than is committed: the rest may yet be written again.
	if f.offset < st.Size {
		p = p[:min(int64(len(p)), st.Size-f.offset)]
		n, err = f.readAt(st.Name, p, f.offset)
		if err != nil {
			return 0, false, err
		}
		if n > 0 {
			f.offset += int64(n)
			f.midLine, f.checked = p[n-1] != '\n', true
		}
		return n, false, nil
	}
	if !f.checked && f.offset == st.Size {
		if f.offset > 0 {
			var last [1]byte
			if _, err := f.readAt(st.Name, last[:], f.offset-1); err != nil {
				return 0, false, err
			}
			f.midLine = last[0] != '\n'
		}
		f.checked = true
	}
	if partial, ok := f.h.partial(f.session); ok && f.checked && !f.midLine {
		key := partial.ID + "\x00" + partial.Text
		if key != f.sent && time.Since(f.sentAt) >= partialEvery {
			line, err := transcript.Encode(partial)
			if err != nil {
				return 0, false, err
			}
			f.sent, f.sentAt = key, time.Now()
			n = copy(p, line)
			f.rest = line[n:]
			return n, false, nil
		}
	}
	// An idle session may be prompted again, so only an ended one is over,
	// and only once its logs are saved.
	return 0, st.Ended && st.Holder == "" && len(st.Unfinished) == 0, nil
}

func (f *follow) readAt(name string, p []byte, offset int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, nil
	}
	if f.file == nil {
		file, err := os.Open(transcript.Path(f.h.dbPath, name))
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		f.file = file
	}
	n, err := f.file.ReadAt(p, offset)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

func (f *follow) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	if f.file != nil {
		return f.file.Close()
	}
	return nil
}
