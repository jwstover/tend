package runner

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/workflow"
)

// A daemon killed just as it started a step leaves a record with no pid.
// The process is found by its session id all the same, so that it is never
// resumed beside itself.
func TestRecoverFindsAProcessNeverRecorded(t *testing.T) {
	const session = "11111111-2222-4333-8444-555555555555"
	c := exec.Command("sh", "-c", "sleep 30; true", "claude", "-p", "--session-id", session)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { _ = c.Wait(); close(gone) }()
	t.Cleanup(func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL); <-gone })

	log := filepath.Join(t.TempDir(), "1.jsonl")
	e := ProcExec{DBPath: "db"}
	if err := writeAttempt(log, attempt{DB: "db", StepRunID: 1, Session: session, Live: true}); err != nil {
		t.Fatal(err)
	}
	got, err := e.Recover(context.Background(), StepExec{StepRun: workflow.StepRun{ID: 1, SessionExternalID: session, LogPath: log}})
	if err != nil || got.Found {
		t.Fatalf("Recover = %+v, %v", got, err)
	}
	select {
	case <-gone:
	default:
		t.Fatal("Recover returned with the process still running")
	}
	if a, _ := readAttempt(recordPath(log)); a.Live {
		t.Fatalf("record still live: %+v", a)
	}
}

// Killed before claude got going, a step leaves no session to resume. The
// attempt that finds that out does not fail the run: the step is started.
func TestResumeOfASessionNeverStartedStartsTheStep(t *testing.T) {
	f := newFixture(t)
	f.step("implement", workflow.StepAgent)
	run := f.run()
	ex := &neverStarted{s: f.s}
	r := &Runner{Store: f.s, Exec: ex, Log: io.Discard}

	// The first runner dies before claude is started.
	ctx, die := context.WithCancel(f.ctx)
	ex.die = die
	_ = r.Run(ctx, run.ID, false)
	ex.die = nil
	if err := r.Run(f.ctx, run.ID, true); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := f.getRun(run.ID); got.State != workflow.RunDone {
		t.Fatalf("run = %+v, want done", got)
	}
	if !slices.Equal(ex.resumes, []bool{true, false}) {
		t.Errorf("attempts resumed = %v, want a resume then a fresh start", ex.resumes)
	}
}

type neverStarted struct {
	s       *store.Store
	die     context.CancelFunc
	resumes []bool
}

func (*neverStarted) Check() error { return nil }

func (e *neverStarted) Run(ctx context.Context, req StepExec) (agent.HeadlessResult, error) {
	if e.die != nil {
		// It dies with the session recorded and no prompt given.
		if err := openSession(ctx, e.s, &req); err != nil {
			return agent.HeadlessResult{}, err
		}
		e.die()
		return agent.HeadlessResult{}, context.Canceled
	}
	e.resumes = append(e.resumes, req.Resume)
	if req.Resume {
		return agent.HeadlessResult{Found: true, IsError: true, NoSession: true}, errors.New("exit status 1")
	}
	if err := openSession(ctx, e.s, &req); err != nil {
		return agent.HeadlessResult{}, err
	}
	return agent.HeadlessResult{Found: true, Text: "done"}, nil
}
