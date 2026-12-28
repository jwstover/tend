package runner

import (
	"context"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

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
