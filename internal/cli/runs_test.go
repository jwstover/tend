package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/runhost"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/workflow"
)

// runStore is what the fake daemon writes through; the fake and the real
// store both have it.
type runStore interface {
	runner.RestartStore
	GetRun(ctx context.Context, id int64) (workflow.Run, error)
	RetryRun(ctx context.Context, id int64) error
	CreateRun(ctx context.Context, workflowID, taskID int64, cwd string) (workflow.Run, error)
	SetRunState(ctx context.Context, id int64, st workflow.RunState) error
	FinishStepRun(ctx context.Context, id int64, outcome, deliverable string) error
}

// fakeRuns stands in for the daemon: it makes the same writes on the
// test's store and records what it was asked.
type fakeRuns struct {
	s    runStore
	logs logStore
	// err, when set, is every call's answer, as an unreachable daemon.
	err   error
	calls []fakeCall
	// beaten, when set, is another client answering just before Decide.
	beaten func()
}

// logStore is what following a log reads.
type logStore interface {
	GetRun(ctx context.Context, id int64) (workflow.Run, error)
	GetStepRun(ctx context.Context, id int64) (workflow.StepRun, error)
}

type fakeCall struct {
	name  string
	runID int64
	flag  bool // Resume's startOver, Retry's fresh, StartSchedule's dueOnly
}

// No test may reach a real daemon: one that has not stubbed it gets this.
func init() {
	openRuns = func(string) RunControl { return &fakeRuns{err: errors.New("the test stubbed no daemon")} }
}

// stubDaemon points openRuns at a fake over s for one test.
func stubDaemon(t *testing.T, s any) *fakeRuns {
	t.Helper()
	old := openRuns
	t.Cleanup(func() { openRuns = old })
	f := &fakeRuns{}
	f.s, _ = s.(runStore)
	f.logs, _ = s.(logStore)
	openRuns = func(string) RunControl { return f }
	return f
}

func (f *fakeRuns) note(name string, id int64, flag bool) error {
	f.calls = append(f.calls, fakeCall{name, id, flag})
	return f.err
}

func (f *fakeRuns) Ping(context.Context) error { return f.note("ping", 0, false) }
func (f *fakeRuns) Close() error               { return nil }

func (f *fakeRuns) Start(ctx context.Context, workflowID, taskID int64, cwd string) (int64, error) {
	if err := f.note("start", 0, false); err != nil {
		return 0, err
	}
	run, err := f.s.CreateRun(ctx, workflowID, taskID, cwd)
	return run.ID, err
}

func (f *fakeRuns) StartSchedule(ctx context.Context, id int64, dueOnly bool) (int64, string, error) {
	if err := f.note("schedule", id, dueOnly); err != nil {
		return 0, "", err
	}
	return runhost.Control{Store: f.s.(runhost.ControlStore)}.StartSchedule(ctx, id, dueOnly)
}

func (f *fakeRuns) Pause(ctx context.Context, id int64) error {
	if err := f.note("pause", id, false); err != nil {
		return err
	}
	return f.s.SetRunState(ctx, id, workflow.RunPaused)
}

func (f *fakeRuns) Cancel(ctx context.Context, id int64) error {
	if err := f.note("cancel", id, false); err != nil {
		return err
	}
	return f.s.SetRunState(ctx, id, workflow.RunCancelled)
}

func (f *fakeRuns) Resume(_ context.Context, id int64, startOver bool) error {
	return f.note("resume", id, startOver)
}

func (f *fakeRuns) Retry(ctx context.Context, id int64, fresh bool) error {
	if err := f.note("retry", id, fresh); err != nil {
		return err
	}
	run, err := f.s.GetRun(ctx, id)
	if err != nil {
		return err
	}
	if fresh && run.CurrentStepRunID != nil {
		if err := runner.RestartStep(ctx, f.s, *run.CurrentStepRunID); err != nil {
			return err
		}
	}
	return f.s.RetryRun(ctx, id)
}

func (f *fakeRuns) Decide(ctx context.Context, id int64, outcome, message string) error {
	if err := f.note("decide", id, false); err != nil {
		return err
	}
	if f.beaten != nil {
		f.beaten()
		return errors.New("no gate waiting to be decided")
	}
	run, err := f.s.GetRun(ctx, id)
	if err != nil {
		return err
	}
	return f.s.FinishStepRun(ctx, *run.CurrentStepRunID, outcome, message)
}

// FollowLog reads the step's file until the step has handed off or the run
// has ended, as run.log does. A cancelled ctx ends it after what is there.
func (f *fakeRuns) FollowLog(ctx context.Context, runID, stepRunID, offset int64) io.ReadCloser {
	_ = f.note("log", runID, false)
	r, w := io.Pipe()
	go func() {
		for {
			run, err := f.logs.GetRun(ctx, runID)
			if err != nil {
				w.CloseWithError(err)
				return
			}
			sr, err := f.logs.GetStepRun(ctx, stepRunID)
			if err != nil {
				w.CloseWithError(err)
				return
			}
			done := run.State.Terminal() || sr.Finished()
			if data, err := os.ReadFile(sr.LogPath); err == nil && int64(len(data)) > offset {
				if _, err := w.Write(data[offset:]); err != nil {
					return
				}
				offset = int64(len(data))
			}
			if done {
				w.Close()
				return
			}
			select {
			case <-ctx.Done():
				w.CloseWithError(ctx.Err())
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	return r
}
