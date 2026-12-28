package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/jwstover/tend/internal/task"
)

// A request carried out again starts a holder under the same name, whose log
// has to be saved like any other.
func TestAHolderNameUsedAgain(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tend.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	made, err := s.AddTask(ctx, "a task")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := s.CreateAgentSession(ctx, task.Session{TaskID: made.ID, Agent: "claude", Holder: "s-1", Status: task.SessionIdle}, "s-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	release := func(holder string) {
		t.Helper()
		if _, err := s.ReleaseSession(ctx, sess.ID, holder, task.SessionIdle, ""); err != nil {
			t.Fatal(err)
		}
	}
	hold := func(holder string) task.HolderTranscript {
		t.Helper()
		if ok, err := s.HoldSession(ctx, sess.ID, holder, task.SessionStarting); err != nil || !ok {
			t.Fatalf("holding: %v %v", ok, err)
		}
		got, ok, err := s.HolderTranscript(ctx, holder)
		if err != nil || !ok {
			t.Fatalf("no transcript row: %v %v", ok, err)
		}
		return got
	}
	release("s-1")
	first := hold("p-1")
	first.Position = 40
	if _, err := s.CommitTranscript(ctx, first); err != nil {
		t.Fatal(err)
	}
	release("p-1")
	// Its log is still there: the row stands.
	if got := hold("p-1"); got.Position != 40 || got.Done || got.Generation != 0 {
		t.Errorf("an unfinished holder held again = %+v", got)
	}
	first.Done = true
	if _, err := s.CommitTranscript(ctx, first); err != nil {
		t.Fatal(err)
	}
	release("p-1")
	if got := hold("p-1"); got.Position != 0 || got.Done || got.Generation != 1 {
		t.Errorf("a finished holder held again = %+v", got)
	}
}
