package sessionhost

// The host's part of the daemon's work: taking up what an earlier daemon
// left, waking drivers when the database changes, and sending events.

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemon"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/task"
)

// sharedBus is one of several readers of the daemon's changes.
type sharedBus struct {
	daemon.Bus
	changed chan struct{}
}

func (b sharedBus) Changed() <-chan struct{} { return b.changed }

// work runs next beside the host's own work: each hears of every change.
func (h *Host) work(next func(context.Context, daemon.Bus)) func(context.Context, daemon.Bus) {
	return func(ctx context.Context, bus daemon.Bus) {
		var wg sync.WaitGroup
		defer wg.Wait()
		theirs := sharedBus{bus, make(chan struct{}, 1)}
		ourChanges := make(chan struct{}, 1)
		if next != nil {
			wg.Go(func() { next(ctx, theirs) })
		}
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-bus.Changed():
				}
				for _, c := range []chan struct{}{theirs.changed, ourChanges} {
					select {
					case c <- struct{}{}:
					default:
					}
				}
			}
		})
		h.run(ctx, bus, ourChanges)
	}
}

func (h *Host) run(ctx context.Context, bus daemon.Bus, changed <-chan struct{}) {
	defer h.Close()
	h.recover(ctx)
	h.sweepTranscripts(ctx)
	for ctx.Err() == nil {
		h.publish(ctx, bus)
		select {
		case <-ctx.Done():
		case <-changed:
			h.kickAll()
			h.sweepTranscripts(ctx)
			h.takeUp(ctx)
		case <-h.wake:
		}
	}
}

// recover takes up the sessions an earlier daemon left with holders, and
// removes the holders no session has.
func (h *Host) recover(ctx context.Context) {
	held, err := h.store.HeldSessions(ctx)
	if err != nil {
		h.log.Error("looking for sessions to take up", "err", err)
		return
	}
	has := map[string]bool{}
	for _, sess := range held {
		has[sess.Holder] = true
		unlock := h.lock(sess.ID)
		h.attachHeld(ctx, sess)
		unlock()
	}
	for _, hd := range h.found {
		// One started for a request still being settled has a driver.
		if has[hd.RequestID()] || h.driverOf(hd.RequestID()) != nil {
			continue
		}
		h.wg.Go(func() { h.removeOrphan(ctx, hd) })
	}
	h.settleTranscripts(ctx)
}

// takeUp drives again any session whose driver gave up, over a database
// error say: without one, nothing asked of it reaches its agent. A session
// something is working on is left to it.
func (h *Host) takeUp(ctx context.Context) {
	held, err := h.store.HeldSessions(ctx)
	if err != nil {
		return
	}
	for _, sess := range held {
		if h.driverOf(sess.Holder) != nil {
			continue
		}
		if m := h.mutex(sess.ID); m.TryLock() {
			h.attachHeld(ctx, sess)
			m.Unlock()
		}
	}
}

func (h *Host) removeOrphan(ctx context.Context, hd *holder.Holder) {
	// Looked at again: a session may have taken it since.
	held, err := h.store.HeldSessions(ctx)
	if err != nil {
		return
	}
	for _, sess := range held {
		if sess.Holder == hd.RequestID() {
			return
		}
	}
	h.log.Info("removing a holder no session has", "holder", hd.RequestID())
	if err := h.removeHolder(ctx, hd); err != nil {
		h.log.Error("removing a holder", "holder", hd.RequestID(), "err", err)
	}
}

// live is a session the snapshot carries.
func live(s task.Session) bool {
	switch {
	case s.Status == task.SessionEnded:
		return false
	case s.Agent != "":
		return true
	}
	return s.Status != task.SessionUnknown
}

func (h *Host) snapshot(next func(context.Context) (api.SnapshotEvent, error)) func(context.Context) (api.SnapshotEvent, error) {
	return func(ctx context.Context) (api.SnapshotEvent, error) {
		var snap api.SnapshotEvent
		if next != nil {
			var err error
			if snap, err = next(ctx); err != nil {
				return snap, err
			}
		}
		sessions, err := h.store.AllSessions(ctx)
		if err != nil {
			return snap, err
		}
		for _, s := range sessions {
			if live(s) {
				snap.Sessions = append(snap.Sessions, sessionRecord(s))
			}
		}
		perms, err := h.permissions(ctx, 0)
		snap.Approvals = append(snap.Approvals, perms...)
		return snap, err
	}
}

// publish sends session.changed and approval.changed for what differs from
// what was last sent.
func (h *Host) publish(ctx context.Context, bus daemon.Bus) {
	if err := h.publishSessions(ctx, bus); err != nil && ctx.Err() == nil {
		h.log.Error("publishing sessions", "err", err)
	}
	if err := h.publishPermissions(ctx, bus); err != nil && ctx.Err() == nil {
		h.log.Error("publishing permission requests", "err", err)
	}
}

func (h *Host) publishSessions(ctx context.Context, bus daemon.Bus) error {
	sessions, err := h.store.AllSessions(ctx)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		was, sent := h.sentSessions[s.ID]
		// One that was live and is not is sent once more, as it ended.
		if !live(s) && !sent {
			continue
		}
		rec := sessionRecord(s)
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if was != string(b) {
			bus.Publish(api.EventSessionChanged, string(rec.ID), func(seq uint64) any {
				return api.SessionChangedEvent{Seq: seq, Session: rec}
			})
		}
		h.sentSessions[s.ID] = string(b)
		if !live(s) {
			delete(h.sentSessions, s.ID)
		}
	}
	return nil
}

func (h *Host) publishPermissions(ctx context.Context, bus daemon.Bus) error {
	open, err := h.store.OpenPermissions(ctx, 0)
	if err != nil {
		return err
	}
	send := func(p task.SessionPermission) error {
		rec, err := permissionRecord(ctx, h.store, p)
		if err != nil {
			return err
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if h.sentPermissions[p.ID] != string(b) {
			bus.Publish(api.EventApprovalChanged, string(rec.ID), func(seq uint64) any {
				return api.ApprovalChangedEvent{Seq: seq, Approval: rec}
			})
		}
		h.sentPermissions[p.ID] = string(b)
		return nil
	}
	still := map[int64]bool{}
	for _, p := range open {
		still[p.ID] = true
		if err := send(p); err != nil {
			return err
		}
	}
	for id := range h.sentPermissions {
		if still[id] {
			continue
		}
		p, err := h.store.GetPermission(ctx, id)
		if err == nil {
			err = send(p)
		}
		if err != nil && !errors.Is(err, task.ErrPermissionNotFound) && !errors.Is(err, task.ErrSessionNotFound) {
			return err
		}
		delete(h.sentPermissions, id)
	}
	return nil
}
