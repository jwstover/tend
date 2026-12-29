package sessionhost_test

// Workflow steps whose agent leaves a command running and is woken by it.

import (
	"context"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemonclient"
)

// A step is not over while its agent waits for a command, wakes when that
// ends, and works on; what it says last is the step's.
func TestStepWaitsForItsAgentToWake(t *testing.T) {
	for _, killed := range []bool{false, true} {
		name := "watched"
		if killed {
			name = "over a daemon killed while waiting"
		}
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "")
			run := r.startRun(nil, "wakes all well")
			r.sent("wakes all well")
			sess := r.stepSession(run)
			r.eventually("the prompt's turn to end", func() bool { return r.get(sess.ID).Status == api.StatusIdle })
			if killed {
				r.kill()
				r.revive()
			}
			time.Sleep(1500 * time.Millisecond) // past the settling
			if got := r.run(run).Run.State; got != api.RunRunning {
				t.Fatalf("run state with a command running = %s", got)
			}
			r.flag("bg-done", true)
			r.eventually("the agent to wake", func() bool { return len(r.did("woke.txt")) == 1 })
			time.Sleep(1500 * time.Millisecond)
			if got := r.run(run).Run.State; got != api.RunRunning {
				t.Fatalf("run state with the agent at work = %s", got)
			}
			r.flag("done", true)
			got := r.runState(run, api.RunDone)
			if got.Steps[0].Deliverable != "it is over: all well" {
				t.Errorf("deliverable = %q", got.Steps[0].Deliverable)
			}
			want(t, "prompts", r.did("prompts.txt"), "wakes all well")
			r.released()
		})
	}
}

func TestStepFailsWithItsAgentsOwnTurn(t *testing.T) {
	r := newRig(t, "")
	run := r.startRun(nil, "wakes fail")
	r.flag("bg-done", true)
	r.flag("done", true)
	if got := r.runState(run, api.RunFailed); got.Run.Error == "" {
		t.Error("the failed run says nothing")
	}
}

// Pausing stops what the agent waits for, or the turn it takes by itself,
// and resuming goes on with the step rather than taking it as done.
func TestPauseStopsBackgroundWork(t *testing.T) {
	for _, c := range []struct{ name, stopped string }{{"waiting", "bg-1"}, {"at work", "turn-1"}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, "")
			run := r.startRun(nil, "wakes x")
			r.sent("wakes x")
			sess := r.stepSession(run)
			r.eventually("the prompt's turn to end", func() bool { return r.get(sess.ID).Status == api.StatusIdle })
			if c.stopped == "turn-1" {
				r.flag("bg-done", true)
				r.eventually("the agent to wake", func() bool { return len(r.did("woke.txt")) == 1 })
			}
			r.must(api.MethodRunPause, api.RunActionParams{RequestID: daemonclient.NewRequestID(), RunID: run}, nil)
			r.runState(run, api.RunPaused)
			r.eventually("it to be stopped", func() bool {
				got := r.did("stops.txt")
				return len(got) > 0 && got[0] == c.stopped
			})
			r.eventually("the session to be idle", func() bool { return r.get(sess.ID).Status == api.StatusIdle })
			time.Sleep(500 * time.Millisecond)
			r.must(api.MethodRunResume, api.RunResumeParams{RequestID: daemonclient.NewRequestID(), RunID: run}, nil)
			r.runState(run, api.RunDone)
			if got := r.did("prompts.txt"); len(got) != 2 {
				t.Errorf("prompts = %q, want the step's and one to go on", got)
			}
		})
	}
}

// A daemon told to stop while a step's agent is getting ready leaves the run
// for the next one.
func TestStoppingTheDaemonMidStartFailsNoRun(t *testing.T) {
	r := newRig(t, "")
	r.flag("slow-init", true)
	run := r.startRun(nil, "say hi")
	r.eventually("the handshake", func() bool { return len(r.did("initialize.txt")) == 1 })
	if err := r.client.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.revive()
	r.runState(run, api.RunDone)
	want(t, "prompts", r.did("prompts.txt"), "say hi")
}
