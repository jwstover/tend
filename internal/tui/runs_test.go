package tui

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/jwstover/tend/internal/runhost"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/workflow"
)

// testDaemon stands in for the daemon in every test, so none reaches a real
// one. It makes the same writes on the store of the app under test and
// records what it was asked.
var testDaemon = &fakeDaemon{}

func init() { openRuns = func(string) RunControl { return testDaemon } }

type daemonCall struct {
	name  string
	runID int64
	flag  bool // Resume's startOver, Retry's fresh
}

type fakeDaemon struct {
	s *store.Store
	// err, when set, is every change's answer.
	err     error
	driving bool
	calls   []daemonCall
}

func (f *fakeDaemon) StopSession(_ context.Context, id int64) error {
	return f.note("stop-session", id, false)
}

// sentOn reports whether the run was told to go on: resumed, or its step
// finished by hand.
func (f *fakeDaemon) sentOn(runID int64) bool {
	return slices.ContainsFunc(append(f.named("resume"), f.named("finish")...),
		func(c daemonCall) bool { return c.runID == runID })
}

// resetDaemon points testDaemon at a test's store.
func resetDaemon(t *testing.T, s *store.Store) {
	t.Helper()
	*testDaemon = fakeDaemon{s: s, driving: testDaemon.driving}
}

func (f *fakeDaemon) note(name string, id int64, flag bool) error {
	f.calls = append(f.calls, daemonCall{name, id, flag})
	if f.err == nil && f.s == nil {
		return errors.New("the test gave the daemon no store")
	}
	return f.err
}

// named is the calls of one kind.
func (f *fakeDaemon) named(name string) (out []daemonCall) {
	for _, c := range f.calls {
		if c.name == name {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeDaemon) Ping(context.Context) error { return f.err }
func (f *fakeDaemon) Close() error               { return nil }

func (f *fakeDaemon) Start(ctx context.Context, workflowID, taskID int64, cwd string) (int64, error) {
	if err := f.note("start", 0, false); err != nil {
		return 0, err
	}
	run, err := f.s.CreateRun(ctx, workflowID, taskID, cwd)
	return run.ID, err
}

func (f *fakeDaemon) StartSchedule(ctx context.Context, id int64, dueOnly bool) (int64, string, error) {
	if err := f.note("schedule", id, dueOnly); err != nil {
		return 0, "", err
	}
	return runhost.Control{Store: f.s}.StartSchedule(ctx, id, dueOnly)
}

func (f *fakeDaemon) Pause(ctx context.Context, id int64) error {
	if err := f.note("pause", id, false); err != nil {
		return err
	}
	return f.s.SetRunState(ctx, id, workflow.RunPaused)
}

func (f *fakeDaemon) Cancel(ctx context.Context, id int64) error {
	if err := f.note("cancel", id, false); err != nil {
		return err
	}
	return f.s.SetRunState(ctx, id, workflow.RunCancelled)
}

func (f *fakeDaemon) Resume(ctx context.Context, id int64, startOver bool) error {
	if err := f.note("resume", id, startOver); err != nil {
		return err
	}
	if !startOver {
		return nil
	}
	run, err := f.s.GetRun(ctx, id)
	if err != nil || run.CurrentStepRunID == nil {
		return err
	}
	return runner.RestartStep(ctx, f.s, *run.CurrentStepRunID)
}

func (f *fakeDaemon) Retry(_ context.Context, id int64, fresh bool) error {
	return f.note("retry", id, fresh)
}

func (f *fakeDaemon) finish(ctx context.Context, id int64, outcome, text string) error {
	run, err := f.s.GetRun(ctx, id)
	if err != nil {
		return err
	}
	return f.s.FinishStepRun(ctx, *run.CurrentStepRunID, outcome, text)
}

func (f *fakeDaemon) FinishStep(ctx context.Context, id int64, outcome, deliverable string) error {
	if err := f.note("finish", id, false); err != nil {
		return err
	}
	return f.finish(ctx, id, outcome, deliverable)
}

func (f *fakeDaemon) Decide(ctx context.Context, id int64, outcome, message string) error {
	if err := f.note("decide", id, false); err != nil {
		return err
	}
	return f.finish(ctx, id, outcome, message)
}

func (f *fakeDaemon) Driving(context.Context, int64) (bool, error) { return f.driving, nil }

// FollowLog fails, so a live step's log is read from its file.
func (f *fakeDaemon) FollowLog(context.Context, int64, int64, int64) io.ReadCloser {
	return io.NopCloser(failingReader{})
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("no daemon in tests") }
