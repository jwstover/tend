package sessionhost

// Saving each session's conversation (tend task #333). A driver translates
// every record of its holder's log as it reads it. What a record completes
// is appended to the session's file and then committed to the database with
// the log offset, so that a daemon stopped anywhere in between reads the log
// again and neither loses nor doubles an item: the file is cut back to what
// was committed, and the translation of a log is the same every time.
//
// Before a holder is removed, with its log, finishTranscript reads that log
// to its end. It is the one way a holder is removed.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/transcript"
	"github.com/jwstover/tend/internal/transcript/fromacp"
)

// recorder is a driver's side of its session's transcript.
type recorder struct {
	tr *fromacp.Translator
	// waiting are the items of a session that has no row yet.
	waiting []fromacp.Item
	last    int64 // the log offset of the last of them
	// broken stops saving after a failure: a later item saved would mark
	// the lost ones as saved. finishTranscript reads them from the log.
	broken bool
}

// translator translates the log of a holder, telling apart the ids of those
// that had the same name.
func translator(name string, generation int64) *fromacp.Translator {
	if generation > 0 {
		name += "." + strconv.FormatInt(generation, 10)
	}
	return fromacp.New(name)
}

// record translates a record the driver has read, and saves what it
// completed.
func (d *driver) record(ctx context.Context, rec holder.Record) {
	// An end the reader made up is no record of the log: finishTranscript,
	// which every removal goes through, closes what it cuts off.
	if rec.Kind == holder.Ended && len(rec.Raw) == 0 {
		return
	}
	if d.rec.tr == nil {
		var generation int64
		if d.setup.sessionID != 0 {
			t, _, err := d.h.store.HolderTranscript(context.WithoutCancel(ctx), d.name())
			if err != nil {
				d.rec.broken = true
				d.log.error("reading the transcript", err)
			}
			generation = t.Generation
		}
		d.rec.tr = translator(d.name(), generation)
	}
	items := d.rec.tr.Apply(rec)
	if d.setup.sessionID == 0 {
		if len(items) > 0 {
			d.rec.waiting, d.rec.last = append(d.rec.waiting, items...), rec.Next
		}
		return
	}
	d.h.setPartial(d.setup.sessionID, nil)
	d.saveItems(ctx, rec.Next, items)
	// Part of a message is only worth sending once the log is caught up.
	if partial, ok := d.rec.tr.Partial(); ok && rec.Next >= d.until {
		d.h.setPartial(d.setup.sessionID, &partial)
	}
}

// saveWaiting saves what was read before the session had its row.
func (d *driver) saveWaiting(ctx context.Context) {
	d.saveItems(ctx, d.rec.last, d.rec.waiting)
	d.rec.waiting = nil
}

func (d *driver) saveItems(ctx context.Context, position int64, items []fromacp.Item) {
	if len(items) == 0 || d.rec.broken {
		return
	}
	ctx = context.WithoutCancel(ctx)
	defer d.h.lockTranscript(d.setup.sessionID)()
	t, ok, err := d.h.store.HolderTranscript(ctx, d.name())
	if err == nil && ok && !t.Done && position > t.Position {
		t.Position = position
		err = d.h.appendItems(ctx, t, items)
	}
	if err != nil {
		d.rec.broken = true
		d.log.error("saving the transcript", err)
	}
}

// appendItems adds items to t's file and commits them with t's position. The
// caller holds the session's transcript lock.
func (h *Host) appendItems(ctx context.Context, t task.HolderTranscript, items []fromacp.Item) error {
	path := transcript.Path(h.dbPath, t.Name)
	if len(items) > 0 {
		now := time.Now().UTC()
		out := make([]api.TranscriptItem, len(items))
		for i, item := range items {
			out[i] = item.TranscriptItem
			out[i].At = now
			if id, ok := promptID(item.PromptKey); ok {
				device, err := h.store.PromptDevice(ctx, t.SessionID, id)
				if err != nil {
					return err
				}
				from := actor(device)
				out[i].From = &from
			}
		}
		size, err := transcript.Append(path, t.Size, out)
		if err != nil {
			return err
		}
		t.Size = size
	}
	ok, err := h.store.CommitTranscript(ctx, t)
	if err != nil {
		return err
	}
	if !ok { // the task was deleted meanwhile
		return transcript.Remove(h.dbPath, t.Name)
	}
	return nil
}

// finishTranscript saves all of a holder's log that is not saved yet,
// stopping the holder first so that there is no more to come. A holder no
// session has, or whose session is gone, has nothing to save.
func (h *Host) finishTranscript(ctx context.Context, hd *holder.Holder) error {
	ctx = context.WithoutCancel(ctx)
	t, ok, err := h.store.HolderTranscript(ctx, hd.RequestID())
	if err != nil || !ok {
		return err
	}
	defer h.lockTranscript(t.SessionID)()
	// Looked at again: someone else may have finished it.
	if t, ok, err = h.store.HolderTranscript(ctx, hd.RequestID()); err != nil || !ok || t.Done {
		return err
	}
	if err := hd.Stop(ctx); err != nil {
		return fmt.Errorf("stopping the holder: %w", err)
	}
	conn, err := hd.Attach(0)
	if err != nil {
		return err
	}
	defer conn.Close()
	tr := translator(hd.RequestID(), t.Generation)
	var items []fromacp.Item
	position := t.Position
	for {
		rec, err := conn.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		out := tr.Apply(rec)
		// An end the reader made up is no further along than the last
		// record, and closes a message that record left open.
		if rec.Next > t.Position || len(rec.Raw) == 0 {
			items = append(items, out...)
		}
		position = max(position, rec.Next)
	}
	h.setPartial(t.SessionID, nil)
	t.Position, t.Done = position, true
	return h.appendItems(ctx, t, items)
}

// removeHolder saves a holder's log and deletes it. A log that could not be
// saved is kept, for the next daemon to try.
func (h *Host) removeHolder(ctx context.Context, hd *holder.Holder) error {
	if err := h.finishTranscript(ctx, hd); err != nil {
		return fmt.Errorf("saving the transcript: %w", err)
	}
	return hd.Remove(context.WithoutCancel(ctx))
}

// finishEarlier saves the logs of a session's earlier holders, so that a new
// one's items come after theirs. next is the holder about to be started. The
// caller holds the session's lock.
func (h *Host) finishEarlier(ctx context.Context, sessionID int64, next string) error {
	st, err := h.store.SessionTranscript(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, name := range st.Unfinished {
		if name == next {
			continue
		}
		if err := h.finishNamed(ctx, sessionID, name); err != nil {
			return unavailable("the session's last conversation could not be saved: %v", err)
		}
	}
	return nil
}

// finishNamed saves the log of a holder known by name, or records that there
// is no log to save. The caller holds the session's lock, so none is being
// started.
func (h *Host) finishNamed(ctx context.Context, sessionID int64, name string) error {
	hd, outcome := h.holders.Lookup("", name)
	switch outcome {
	case holder.Created:
		return h.finishTranscript(ctx, hd)
	case holder.NotCreated:
		defer h.lockTranscript(sessionID)()
		t, ok, err := h.store.HolderTranscript(ctx, name)
		if err != nil || !ok || t.Done {
			return err
		}
		t.Done = true
		_, err = h.store.CommitTranscript(ctx, t)
		return err
	}
	return errors.New("cannot tell whether it has a holder")
}

// neverStarted records that a holder a session was given has no log, having
// failed to start. The caller holds the session's lock.
func (h *Host) neverStarted(ctx context.Context, sessionID int64, name string) {
	if err := h.finishNamed(context.WithoutCancel(ctx), sessionID, name); err != nil {
		h.log.Error("saving a transcript", "holder", name, "err", err)
	}
}

// settleTranscripts marks as saved the logs that are not there to save, so
// that nothing waits for them.
func (h *Host) settleTranscripts(ctx context.Context) {
	names, err := h.store.UnfinishedTranscripts(ctx)
	if err != nil {
		h.log.Error("looking for unsaved transcripts", "err", err)
		return
	}
	for _, name := range names {
		t, ok, err := h.store.HolderTranscript(ctx, name)
		if err != nil || !ok {
			continue
		}
		unlock := h.lock(t.SessionID)
		st, err := h.store.SessionTranscript(ctx, t.SessionID)
		// One the session still has is its driver's, and one with a log is
		// saved by whoever removes it.
		if err == nil && st.Holder != name {
			if _, outcome := h.holders.Lookup("", name); outcome == holder.NotCreated {
				err = h.finishNamed(ctx, t.SessionID, name)
			}
		}
		unlock()
		if err != nil {
			h.log.Error("saving a transcript", "holder", name, "err", err)
		}
	}
}

func (h *Host) sweepTranscripts(ctx context.Context) {
	if err := h.store.SweepTranscripts(ctx); err != nil && ctx.Err() == nil {
		h.log.Error("deleting the transcripts of deleted tasks", "err", err)
	}
}

// lockTranscript serializes what writes one session's file.
func (h *Host) lockTranscript(sessionID int64) (unlock func()) {
	h.mu.Lock()
	m := h.files[sessionID]
	if m == nil {
		m = &sync.Mutex{}
		h.files[sessionID] = m
	}
	h.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// setPartial holds the message a session's agent is writing, for those
// following its transcript.
func (h *Host) setPartial(sessionID int64, item *api.TranscriptItem) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if item == nil {
		delete(h.partials, sessionID)
		return
	}
	h.partials[sessionID] = *item
}

func (h *Host) partial(sessionID int64) (api.TranscriptItem, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	item, ok := h.partials[sessionID]
	return item, ok
}
