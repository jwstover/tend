package daemonclient

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/jwstover/tend/internal/api"
)

// streamWindow is how many unread bytes a stream may hold.
const streamWindow = 256 << 10

// Stream is one stream's bytes. Read returns io.EOF at its end and
// ErrDisconnected if the connection was lost first. A stream that is not
// read holds up nothing else.
type Stream struct {
	link *link
	id   uint32

	mu    sync.Mutex
	cond  *sync.Cond
	data  []byte
	end   error
	spent int // read since credit was last granted
}

// OpenStream calls a method that opens a stream, such as run.log.
func (c *Client) OpenStream(ctx context.Context, method string, params any) (*Stream, error) {
	l, err := c.shared(ctx)
	if err != nil {
		return nil, err
	}
	var res api.StreamResult
	if err := l.call(ctx, method, params, &res); err != nil {
		return nil, err
	}
	s := &Stream{link: l, id: res.Stream}
	s.cond = sync.NewCond(&s.mu)
	l.mu.Lock()
	if l.err != nil {
		l.mu.Unlock()
		return nil, ErrDisconnected
	}
	l.streams[s.id] = s
	l.mu.Unlock()
	// The daemon sends nothing before this, so nothing was missed.
	if err := s.grant(streamWindow); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Stream) grant(n int) error {
	_, _, err := s.link.send(api.MethodStreamCredit,
		api.StreamCreditParams{Stream: s.id, Bytes: int64(n)}, false)
	return err
}

func (s *Stream) add(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.end == nil {
		s.data = append(s.data, data...)
		s.cond.Broadcast()
	}
}

func (s *Stream) finish(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.end == nil {
		s.end = err
		s.cond.Broadcast()
	}
}

// Read returns what has arrived, waiting when nothing has.
func (s *Stream) Read(p []byte) (int, error) {
	s.mu.Lock()
	for len(s.data) == 0 && s.end == nil {
		s.cond.Wait()
	}
	if len(s.data) == 0 {
		defer s.mu.Unlock()
		return 0, s.end
	}
	n := copy(p, s.data)
	s.data = s.data[n:]
	s.spent += n
	var more int
	if s.spent >= streamWindow/2 && s.end == nil {
		more, s.spent = s.spent, 0
	}
	s.mu.Unlock()
	if more > 0 {
		_ = s.grant(more) // a lost connection shows on the next Read
	}
	return n, nil
}

// Close closes the stream. It may be called while a Read waits.
func (s *Stream) Close() error {
	s.link.mu.Lock()
	_, open := s.link.streams[s.id]
	delete(s.link.streams, s.id)
	s.link.mu.Unlock()
	s.finish(ErrClosed)
	if open {
		_, _, _ = s.link.send(api.MethodStreamClose, api.StreamCloseParams{Stream: s.id}, false)
	}
	return nil
}

// Follow reads a file stream from a byte offset, opening it again where it
// left off whenever the connection is lost. params builds the method's
// parameters for an offset.
func (c *Client) Follow(ctx context.Context, method string, offset int64, params func(offset int64) any) io.ReadCloser {
	ctx, cancel := context.WithCancel(ctx)
	f := &follower{ctx: ctx, cancel: cancel, client: c, method: method, params: params, offset: offset}
	context.AfterFunc(ctx, f.drop)
	return f
}

type follower struct {
	ctx    context.Context
	cancel context.CancelFunc
	client *Client
	method string
	params func(int64) any
	offset int64

	mu     sync.Mutex
	stream *Stream
}

func (f *follower) current() *Stream {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stream
}

func (f *follower) set(s *Stream) {
	f.mu.Lock()
	f.stream = s
	f.mu.Unlock()
	if s != nil && f.ctx.Err() != nil {
		s.Close()
	}
}

func (f *follower) drop() {
	if s := f.current(); s != nil {
		s.Close()
	}
}

func (f *follower) Close() error {
	f.cancel()
	f.drop()
	return nil
}

func (f *follower) Read(p []byte) (int, error) {
	backoff := reconnectMin
	for {
		if err := f.ctx.Err(); err != nil {
			return 0, err
		}
		s := f.current()
		if s == nil {
			var err error
			s, err = f.client.OpenStream(f.ctx, f.method, f.params(f.offset))
			if errors.Is(err, ErrDisconnected) {
				select {
				case <-f.ctx.Done():
				case <-time.After(backoff):
				}
				backoff = min(2*backoff, reconnectMax)
				continue
			}
			if err != nil {
				return 0, err
			}
			f.set(s)
		}
		n, err := s.Read(p)
		f.offset += int64(n)
		if errors.Is(err, ErrDisconnected) {
			f.set(nil)
			continue
		}
		if errors.Is(err, ErrClosed) && f.ctx.Err() != nil {
			return n, f.ctx.Err()
		}
		return n, err
	}
}
