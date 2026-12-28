package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/jwstover/tend/internal/workflow"
)

func TestGateApprovalsFollowStepRuns(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tend.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	tk, err := s.AddTask(ctx, "ship")
	if err != nil {
		t.Fatal(err)
	}
	wf, err := s.CreateWorkflow(ctx, "wf", "")
	if err != nil {
		t.Fatal(err)
	}
	agentStep, err := s.AddStep(ctx, wf.ID, "build", workflow.StepAgent)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := s.AddStep(ctx, wf.ID, "review", workflow.StepGate)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, wf.ID, tk.ID, "/tmp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateStepRun(ctx, workflow.StepRun{RunID: run.ID, StepID: agentStep.ID}); err != nil {
		t.Fatal(err)
	}
	sr, err := s.CreateStepRun(ctx, workflow.StepRun{RunID: run.ID, StepID: gate.ID, Input: "the diff"})
	if err != nil {
		t.Fatal(err)
	}

	open := func() []workflow.Approval {
		t.Helper()
		got, err := s.OpenApprovals(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := open(); len(got) != 0 {
		t.Fatalf("open before the run waits = %+v, want none", got)
	}
	if _, err := s.ClaimRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunState(ctx, run.ID, workflow.RunWaitingReview); err != nil {
		t.Fatal(err)
	}
	got := open()
	if len(got) != 1 || got[0].StepRunID != sr.ID || got[0].Title != "review" || got[0].Detail != "the diff" {
		t.Fatalf("open = %+v, want the gate alone", got)
	}
	if err := s.FinishStepRun(ctx, sr.ID, "approve", "ok"); err != nil {
		t.Fatal(err)
	}
	if rest := open(); len(rest) != 0 {
		t.Errorf("open after deciding = %+v, want none", rest)
	}
	a, err := s.GetApproval(ctx, got[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.Outcome != "approve" || a.Message != "ok" || a.AnsweredAt == nil {
		t.Errorf("approval = %+v, want it answered approve", a)
	}
	if _, err := s.GetApproval(ctx, 999); !errors.Is(err, workflow.ErrApprovalNotFound) {
		t.Errorf("GetApproval(999) = %v", err)
	}
}

func TestQueueRunKeepsErrorAndRefusesEnded(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tend.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	tk, _ := s.AddTask(ctx, "ship")
	wf, _ := s.CreateWorkflow(ctx, "wf", "")
	run, err := s.CreateRun(ctx, wf.ID, tk.ID, "/tmp")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FailRun(ctx, run.ID, "boom"); err != nil {
		t.Fatal(err)
	}
	if err := s.QueueRun(ctx, run.ID); !errors.Is(err, workflow.ErrRunEnded) {
		t.Fatalf("QueueRun(failed) = %v, want ErrRunEnded", err)
	}
	if err := s.RetryRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.QueueRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != workflow.RunPending || got.Error != "boom" {
		t.Errorf("run = %s %q, want pending with the failure kept", got.State, got.Error)
	}
}
