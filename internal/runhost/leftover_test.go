package runhost

// Steps an earlier daemon left running, when a pause or cancel lands as the
// next daemon starts. The host runs in-process, so that the change can be
// put at an exact point.

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/usage"
	"github.com/jwstover/tend/internal/workflow"
)

// leftExec has one live step process until it is stopped.
type leftExec struct {
	left  runner.Leftover
	block chan struct{} // Stop waits for it

	mu      sync.Mutex
	stopped bool
	ran     bool
}

func (*leftExec) Check() error { return nil }

func (*leftExec) Release(context.Context, workflow.StepRun) error { return nil }

func (*leftExec) Usage(context.Context, workflow.StepRun) (usage.Tokens, error) {
	return usage.Tokens{}, nil
}

func (x *leftExec) Run(ctx context.Context, _ runner.StepExec) (agent.HeadlessResult, error) {
	x.mu.Lock()
	x.ran = true
	x.mu.Unlock()
	<-ctx.Done()
	return agent.HeadlessResult{}, ctx.Err()
}

func (x *leftExec) Recover(ctx context.Context, _ runner.StepExec) (runner.Recovery, error) {
	<-ctx.Done()
	return runner.Recovery{}, ctx.Err()
}

func (x *leftExec) Stop(string) {
	<-x.block
	x.mu.Lock()
	defer x.mu.Unlock()
	x.stopped = true
}

func (x *leftExec) Leftovers() []runner.Leftover { return []runner.Leftover{x.left} }

func (x *leftExec) seen() (stopped, ran bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.stopped, x.ran
}

// hookStore makes a change around the supervisor's first look at the live
// runs.
type hookStore struct {
	*store.Store
	once          sync.Once
	before, after func()
}

func (s *hookStore) ListActiveRuns(ctx context.Context) ([]workflow.Run, error) {
	var after func()
	s.once.Do(func() {
		if s.before != nil {
			s.before()
		}
		after = s.after
	})
	runs, err := s.Store.ListActiveRuns(ctx)
	if after != nil {
		after()
	}
	return runs, err
}

type quietBus struct{}

func (quietBus) Publish(string, string, func(uint64) any) {}
func (quietBus) Changed() <-chan struct{}                 { return nil }

func TestChangeAsTheDaemonStartsStopsTheLeftoverStep(t *testing.T) {
	for _, want := range []workflow.RunState{workflow.RunPaused, workflow.RunCancelled} {
		for _, when := range []string{"before the runs are listed", "before the run is claimed"} {
			t.Run(string(want)+" "+when, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				t.Setenv("XDG_DATA_HOME", t.TempDir())
				s, err := store.Open(ctx, filepath.Join(t.TempDir(), "tend.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				runID, stepRunID := liveRun(t, s)

				x := &leftExec{left: runner.Leftover{RunID: runID, StepRunID: stepRunID}, block: make(chan struct{})}
				h := New(x, nil)
				h.tmux = func(workflow.Run) bool { return false }
				hs := &hookStore{Store: s}
				change := func() {
					if err := s.SetRunState(ctx, runID, want); err != nil {
						t.Error(err)
					}
				}
				if when == "before the runs are listed" {
					hs.before = change
				} else {
					hs.after = change
				}
				h.Attach(hs)
				if !h.driving(runID) {
					t.Error("not driving a run whose step still runs")
				}
				done := make(chan struct{})
				go func() { h.Work(ctx, quietBus{}); close(done) }()
				defer func() { cancel(); <-done }()

				// Long enough for a sweep: the stop has begun and not ended.
				time.Sleep(reconcileEvery + 200*time.Millisecond)
				if !h.driving(runID) {
					t.Error("stopped driving before the step was stopped")
				}
				close(x.block)
				deadline := time.Now().Add(10 * time.Second)
				for h.driving(runID) && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if stopped, ran := x.seen(); !stopped || ran {
					t.Errorf("leftover stopped = %v, step run again = %v; want only stopped", stopped, ran)
				}
				if run, err := s.GetRun(ctx, runID); err != nil || run.State != want {
					t.Errorf("run = %s, %v; want %s", run.State, err, want)
				}
			})
		}
	}
}

// liveRun is a run whose only step was running when its daemon died.
func liveRun(t *testing.T, s *store.Store) (runID, stepRunID int64) {
	t.Helper()
	ctx := context.Background()
	tk, err := s.AddTask(ctx, "task")
	if err != nil {
		t.Fatal(err)
	}
	wf, err := s.CreateWorkflow(ctx, "wf", "")
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.AddStep(ctx, wf.ID, "a", workflow.StepAgent)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, wf.ID, tk.ID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	sr, err := s.CreateStepRun(ctx, workflow.StepRun{RunID: run.ID, StepID: st.ID, SessionExternalID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	return run.ID, sr.ID
}
