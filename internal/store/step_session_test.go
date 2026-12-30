package store

import (
	"context"
	"testing"

	"github.com/jwstover/tend/internal/workflow"
)

// A step's session is resumed with the step run's model and mode: one taken
// over from `claude -p` gets them then, and the runner sets them again before
// it starts an agent for one.
func TestStepSessionKeepsItsStepsOptions(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	tk, err := s.AddTask(ctx, "task")
	if err != nil {
		t.Fatal(err)
	}
	wf, err := s.CreateWorkflow(ctx, "wf", "")
	if err != nil {
		t.Fatal(err)
	}
	step, err := s.AddStep(ctx, wf.ID, "step", workflow.StepAgent)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, wf.ID, tk.ID, "/tmp")
	if err != nil {
		t.Fatal(err)
	}
	sr, err := s.CreateStepRun(ctx, workflow.StepRun{
		RunID: run.ID, StepID: step.ID, Model: "claude-haiku-5-5", PermissionMode: "bypassPermissions",
	})
	if err != nil {
		t.Fatal(err)
	}
	made, err := s.CreateStepRunSession(ctx, sr.ID, tk.ID, "ext", "/tmp", "step", "")
	if err != nil {
		t.Fatal(err)
	}

	check := func(model, mode string) {
		t.Helper()
		got, err := s.GetSession(ctx, made.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Model != model || got.Mode != mode {
			t.Errorf("model, mode = %q, %q, want %q, %q", got.Model, got.Mode, model, mode)
		}
	}
	if ok, err := s.AdoptStepSession(ctx, made.ID); err != nil || !ok {
		t.Fatalf("adopting = %v, %v", ok, err)
	}
	check("claude-haiku-5-5", "bypassPermissions")
	if err := s.SetStepSessionOptions(ctx, made.ID, "opus", ""); err != nil {
		t.Fatal(err)
	}
	check("opus", "")
}
