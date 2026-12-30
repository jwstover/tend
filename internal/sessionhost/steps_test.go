package sessionhost_test

// Workflow steps as sessions: what a permission and a takeover do to a run.

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/workflow"
)

// released waits for every agent of a finished run's sessions to be gone.
func (r *rig) released() {
	r.t.Helper()
	r.eventually("the step's sessions to end", func() bool {
		var out api.SessionListResult
		r.must(api.MethodSessionList, api.SessionListParams{}, &out)
		for _, s := range out.Sessions {
			if s.Status != api.StatusEnded {
				return false
			}
		}
		return r.holders() == 0
	})
}

// startRun makes a workflow of one step on the fake agent "one" per prompt,
// each done leading to the next, and starts it on the rig's task. outcomes,
// when given, are what the first step routes instead.
func (r *rig) startRun(outcomes []string, prompts ...string) api.RunID {
	r.t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, r.db)
	if err != nil {
		r.t.Fatal(err)
	}
	defer s.Close()
	wf, err := s.CreateWorkflow(ctx, "steps", "")
	if err != nil {
		r.t.Fatal(err)
	}
	var steps []workflow.Step
	for i, prompt := range prompts {
		st, err := s.AddStep(ctx, wf.ID, "step"+strconv.Itoa(i), workflow.StepAgent)
		if err != nil {
			r.t.Fatal(err)
		}
		if err := s.SetStepAgent(ctx, st.ID, "one"); err != nil {
			r.t.Fatal(err)
		}
		if err := s.SetStepPrompt(ctx, st.ID, prompt); err != nil {
			r.t.Fatal(err)
		}
		steps = append(steps, st)
	}
	for i := 1; i < len(steps); i++ {
		if _, err := s.SetEdge(ctx, steps[i-1].ID, "done", steps[i].ID, nil); err != nil {
			r.t.Fatal(err)
		}
	}
	for _, o := range outcomes {
		if _, err := s.SetEdge(ctx, steps[0].ID, o, steps[len(steps)-1].ID, nil); err != nil {
			r.t.Fatal(err)
		}
	}
	var out api.RunResult
	r.must(api.MethodRunStart, api.RunStartParams{
		RequestID: daemonclient.NewRequestID(), WorkflowID: api.WorkflowID(strconv.FormatInt(wf.ID, 10)),
		TaskID: r.taskID, Cwd: r.cwd,
	}, &out)
	return out.Run.ID
}

// startStep starts a run of one step on the given agent.
func (r *rig) startStep(agent, model, mode, prompt string) api.RunID {
	r.t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, r.db)
	if err != nil {
		r.t.Fatal(err)
	}
	defer s.Close()
	wf, err := s.CreateWorkflow(ctx, "one step", "")
	if err != nil {
		r.t.Fatal(err)
	}
	st, err := s.AddStep(ctx, wf.ID, "step", workflow.StepAgent)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := errors.Join(s.SetStepAgent(ctx, st.ID, agent), s.SetStepModel(ctx, st.ID, model),
		s.SetStepPermissionMode(ctx, st.ID, mode), s.SetStepPrompt(ctx, st.ID, prompt)); err != nil {
		r.t.Fatal(err)
	}
	var out api.RunResult
	r.must(api.MethodRunStart, api.RunStartParams{
		RequestID: daemonclient.NewRequestID(), WorkflowID: api.WorkflowID(strconv.FormatInt(wf.ID, 10)),
		TaskID: r.taskID, Cwd: r.cwd,
	}, &out)
	return out.Run.ID
}

func (r *rig) run(id api.RunID) api.RunGetResult {
	r.t.Helper()
	var out api.RunGetResult
	r.must(api.MethodRunGet, api.RunGetParams{RunID: id}, &out)
	return out
}

func (r *rig) runState(id api.RunID, want api.RunState) api.RunGetResult {
	r.t.Helper()
	var last api.RunGetResult
	r.eventually("run state "+string(want), func() bool {
		last = r.run(id)
		return last.Run.State == want
	})
	return last
}

// stepSession is the session running a run's first step.
func (r *rig) stepSession(run api.RunID) api.Session {
	r.t.Helper()
	var found api.Session
	r.eventually("the step's session", func() bool {
		var out api.SessionListResult
		r.must(api.MethodSessionList, api.SessionListParams{}, &out)
		if len(out.Sessions) == 0 {
			return false
		}
		found = out.Sessions[0]
		return true
	})
	return found
}

func TestStepPermissionWaitsAsAnApproval(t *testing.T) {
	r := newRig(t, "")
	run := r.startRun(nil, "tool 0s")
	var list api.ApprovalListResult
	r.eventually("an approval of the run's", func() bool {
		r.must(api.MethodApprovalList, api.ApprovalListParams{RunID: run}, &list)
		return len(list.Approvals) == 1
	})
	a := list.Approvals[0]
	if a.Kind != api.ApprovalPermission || a.RunID != run {
		t.Fatalf("approval = %+v", a)
	}
	if got := r.run(run).Run.State; got != api.RunRunning {
		t.Fatalf("run state while asking = %s", got)
	}
	r.eventually("the user to be told", func() bool {
		b, _ := os.ReadFile(r.db + ".notified")
		return string(b) == "touch a file"
	})
	if err := r.answer(a, "allow"); err != nil {
		t.Fatal(err)
	}
	r.runState(run, api.RunDone)
	want(t, "ran", r.did("ran.txt"), "tool")
}

func TestStepIsNudgedOnceThenFails(t *testing.T) {
	r := newRig(t, "")
	run := r.startRun([]string{"approve"}, "say review it", "say after")
	got := r.runState(run, api.RunFailed)
	prompts := r.did("prompts.txt")
	if len(prompts) < 2 || prompts[0] != "say review it" || slices.Contains(prompts, "say after") {
		t.Fatalf("prompts = %q, want the step's and one nudge", prompts)
	}
	if got.Run.Error == "" {
		t.Fatal("the failed run says nothing")
	}
}

func TestPausedStepIsTakenOver(t *testing.T) {
	r := newRig(t, "")
	run := r.startRun(nil, "slow 400")
	r.sent("slow 400")
	sess := r.stepSession(run)
	// The run is driving it: nobody else may.
	if err := r.prompt(sess.ID, "say by hand"); kindOf(err) != api.ErrBusy {
		t.Fatalf("prompt while the run drives: %v", err)
	}
	r.must(api.MethodRunPause, api.RunActionParams{RequestID: daemonclient.NewRequestID(), RunID: run}, nil)
	r.runState(run, api.RunPaused)
	r.eventually("the turn to stop", func() bool { return r.get(sess.ID).Status == api.StatusIdle })
	r.eventually("a prompt to be taken", func() bool { return r.prompt(sess.ID, "say by hand") == nil })
	r.sent("say by hand")
	r.status(sess.ID, api.StatusIdle)
	if got := r.run(run).Run.State; got != api.RunPaused {
		t.Fatalf("run state after typing = %s, want paused", got)
	}
	r.must(api.MethodRunFinishStep, api.RunFinishStepParams{
		RequestID: daemonclient.NewRequestID(), RunID: run, Outcome: "done", Deliverable: "by hand",
	}, nil)
	done := r.runState(run, api.RunDone)
	if len(done.Steps) != 1 || done.Steps[0].Deliverable != "by hand" {
		t.Fatalf("steps = %+v", done.Steps)
	}
	want(t, "prompts", r.did("prompts.txt"), "slow 400", "say by hand")
	r.released()
}

func TestPausedStepIsRerun(t *testing.T) {
	r := newRig(t, "")
	run := r.startRun(nil, "slow 40")
	r.sent("slow 40")
	r.must(api.MethodRunPause, api.RunActionParams{RequestID: daemonclient.NewRequestID(), RunID: run}, nil)
	r.runState(run, api.RunPaused)
	r.must(api.MethodRunResume, api.RunResumeParams{RequestID: daemonclient.NewRequestID(), RunID: run, StartOver: true}, nil)
	r.runState(run, api.RunDone)
	want(t, "prompts", r.did("prompts.txt"), "slow 40", "slow 40")
	r.released()
}
