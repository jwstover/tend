package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/request"
)

func requestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "tend.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRequestIsSavedOncePerDevice(t *testing.T) {
	ctx, s := t.Context(), requestStore(t)
	r := request.Record{ID: "a", Method: "made.up", Params: []byte(`{}`), State: request.Pending}
	if err := s.SaveRequest(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRequest(ctx, r); !errors.Is(err, request.ErrExists) {
		t.Errorf("second save = %v, want ErrExists", err)
	}
	other := r
	other.DeviceID = "phone"
	if err := s.SaveRequest(ctx, other); err != nil {
		t.Errorf("another device's same id: %v", err)
	}

	r.State, r.Result = request.Done, []byte(`{"n":1}`)
	if err := s.FinishRequest(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRequest(ctx, r); err == nil {
		t.Error("a finished request was finished again")
	}
	got, ok, err := s.Request(ctx, "", "a")
	if err != nil || !ok || got.State != request.Done || string(got.Result) != `{"n":1}` {
		t.Errorf("request = %+v, %v, %v", got, ok, err)
	}
	left, err := s.UnfinishedRequests(ctx)
	if err != nil || len(left) != 1 || left[0].DeviceID != "phone" {
		t.Errorf("unfinished = %+v, %v", left, err)
	}
}

func TestWriteRequestIsAllOrNothing(t *testing.T) {
	ctx, s := t.Context(), requestStore(t)
	add := func(fail error) func(context.Context, request.Tx) ([]byte, error) {
		return func(ctx context.Context, tx request.Tx) ([]byte, error) {
			w := tx.(*Store)
			// AddDependency has a transaction of its own, which joins.
			a, err := w.AddTask(ctx, "a")
			if err != nil {
				return nil, err
			}
			b, err := w.AddTask(ctx, "b")
			if err != nil {
				return nil, err
			}
			if err := w.AddDependency(ctx, a.ID, b.ID); err != nil {
				return nil, err
			}
			return []byte(`{}`), fail
		}
	}
	count := func() int {
		tasks, err := s.ListLive(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(tasks)
	}
	r := request.Record{ID: "a", Method: "made.up", Params: []byte(`{}`)}

	refusal := errors.New("no")
	if err := s.WriteRequest(ctx, r, add(refusal)); !errors.Is(err, refusal) {
		t.Fatalf("err = %v", err)
	}
	if _, ok, _ := s.Request(ctx, "", "a"); ok || count() != 0 {
		t.Fatalf("a failed write left a request (%v) or %d tasks", ok, count())
	}

	if err := s.WriteRequest(ctx, r, add(nil)); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Request(ctx, "", "a"); got.State != request.Done || count() != 2 {
		t.Fatalf("request = %+v, %d tasks", got, count())
	}
	if err := s.WriteRequest(ctx, r, add(nil)); !errors.Is(err, request.ErrExists) || count() != 2 {
		t.Fatalf("repeat = %v, %d tasks", err, count())
	}
}

func TestPruneRequestsKeepsRecentAndUnfinished(t *testing.T) {
	ctx, s := t.Context(), requestStore(t)
	for id, state := range map[string]request.State{
		"old": request.Done, "oldUnknown": request.Unknown, "new": request.Refused, "open": request.Pending,
	} {
		if err := s.SaveRequest(ctx, request.Record{ID: id, Method: "made.up", State: state}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE api_requests SET
		created_at = datetime('now', '-40 days'),
		finished_at = CASE WHEN request_id IN ('old', 'oldUnknown')
			THEN datetime('now', '-31 days')
			ELSE CASE WHEN finished_at IS NULL THEN NULL ELSE datetime('now', '-29 days') END END`); err != nil {
		t.Fatal(err)
	}
	n, err := s.PruneRequests(ctx, time.Now().Add(-request.Retention))
	if err != nil || n != 2 {
		t.Fatalf("pruned %d, %v; want 2", n, err)
	}
	for id, want := range map[string]bool{"old": false, "oldUnknown": false, "new": true, "open": true} {
		if _, ok, err := s.Request(ctx, "", id); err != nil || ok != want {
			t.Errorf("%s kept = %v, %v; want %v", id, ok, err, want)
		}
	}
}
