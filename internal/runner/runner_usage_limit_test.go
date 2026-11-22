package runner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/usage"
	"github.com/jwstover/tend/internal/workflow"
)

// usageLimited is the result of a session the account's usage limit cut
// off, shaped like a real one: an error result with the API's 429 and the
// last rate_limit_event rejected. A zero resetsAt leaves the event out,
// as a bare 429 would.
func usageLimited(resetsAt time.Time) agent.HeadlessResult {
	res := agent.HeadlessResult{
		Found: true, IsError: true, Subtype: "success", APIErrorStatus: 429,
		Text: "You've hit your session limit · resets 3:00am (America/New_York)",
	}
	if !resetsAt.IsZero() {
		res.RateLimit = agent.RateLimit{Status: agent.RateLimitRejected, Type: "five_hour", ResetsAt: resetsAt}
	}
	return res
}

// A step cut off by the usage limit waits for the reset and resumes its
// own session instead of failing the run, and both attempts' usage lands
// on the one step run.
func TestRunWaitsOutUsageLimitThenResumesTheSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resetsAt func() time.Time
	}{
		{"reset time from the stream", func() time.Time { return time.Now().Add(30 * time.Millisecond) }},
		{"bare 429 falls back", func() time.Time { return time.Time{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.step("implement", workflow.StepAgent)
			f.step("review", workflow.StepAgent)
			f.edge("implement", "done", "review", nil)
			f.exec.handle = func(_ context.Context, req StepExec) (agent.HeadlessResult, error) {
				if req.StepRun.StepID == f.steps["implement"].ID && !req.Resume {
					logUsage(t, req.StepRun.LogPath, usage.Tokens{Output: 7})
					return usageLimited(tc.resetsAt()), nil
				}
				if err := f.s.FinishStepRun(f.ctx, req.StepRun.ID, workflow.OutcomeDone, "built it"); err != nil {
					t.Errorf("FinishStepRun: %v", err)
				}
				logUsage(t, req.StepRun.LogPath, usage.Tokens{Output: 3})
				return success("Called finish_step."), nil
			}
			run := f.run()
			r := f.runner()
			r.UsageLimitGrace = 10 * time.Millisecond
			r.UsageLimitFallback = 40 * time.Millisecond

			if err := r.Run(f.ctx, run.ID, false); err != nil {
				t.Fatalf("Run: %v\n%s", err, f.log)
			}
			if got := f.getRun(run.ID); got.State != workflow.RunDone {
				t.Errorf("run = %+v, want done", got)
			}
			reqs := f.exec.requests()
			if len(reqs) != 3 {
				t.Fatalf("exec calls = %d, want implement, its resume after the limit, review", len(reqs))
			}
			first, resumed := reqs[0], reqs[1]
			if !resumed.Resume || resumed.StepRun.ID != first.StepRun.ID ||
				resumed.StepRun.SessionExternalID != first.StepRun.SessionExternalID {
				t.Errorf("resume = %+v, want implement's own session resumed on the same step run", resumed)
			}
			if resumed.Prompt != UsageLimitResumePrompt {
				t.Errorf("resume prompt = %q, want UsageLimitResumePrompt", resumed.Prompt)
			}
			srs := f.stepRuns(run.ID)
			if len(srs) != 2 || srs[0].Outcome != workflow.OutcomeDone || srs[0].Deliverable != "built it" {
				t.Fatalf("step runs = %+v, want implement finished done/built it, then review", srs)
			}
			if want := (usage.Tokens{Output: 10}); srs[0].Usage != want {
				t.Errorf("implement Usage = %+v, want both attempts' %+v", srs[0].Usage, want)
			}
			if !strings.Contains(f.log.String(), "hit the usage limit") {
				t.Errorf("runner log should record the wait:\n%s", f.log)
			}
		})
	}
}

// A cancel while the run waits out a usage limit ends the wait without
// resuming the session, and the run stays cancelled.
func TestRunCancelledWhileWaitingOutUsageLimit(t *testing.T) {
	f := newFixture(t)
	f.step("implement", workflow.StepAgent)
	f.exec.handle = func(_ context.Context, _ StepExec) (agent.HeadlessResult, error) {
		return usageLimited(time.Now().Add(time.Hour)), nil
	}
	run := f.run()

	done := make(chan error, 1)
	go func() { done <- f.runner().Run(f.ctx, run.ID, false) }()
	waitFor(t, "the attempt the limit cut off", func() bool { return len(f.exec.requests()) == 1 })
	if err := f.s.SetRunState(f.ctx, run.ID, workflow.RunCancelled); err != nil {
		t.Fatalf("SetRunState(cancelled): %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after cancel = %v, want nil\n%s", err, f.log)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("runner did not stop waiting after the run was cancelled\n%s", f.log)
	}
	if got := f.getRun(run.ID); got.State != workflow.RunCancelled {
		t.Errorf("run = %+v, want still cancelled", got)
	}
	if reqs := f.exec.requests(); len(reqs) != 1 {
		t.Errorf("exec calls = %d, want only the attempt the limit cut off", len(reqs))
	}
	if srs := f.stepRuns(run.ID); len(srs) != 1 || srs[0].Finished() {
		t.Errorf("step runs = %+v, want the one step, unfinished and resumable", srs)
	}
}

// Any other error result still fails the run: only the usage limit is
// waited out.
func TestRunStillFailsOnOtherAPIErrors(t *testing.T) {
	f := newFixture(t)
	f.step("implement", workflow.StepAgent)
	f.exec.handle = func(_ context.Context, _ StepExec) (agent.HeadlessResult, error) {
		return agent.HeadlessResult{Found: true, IsError: true, Subtype: "success", APIErrorStatus: 500, Text: "API Error: 500"}, nil
	}
	run := f.run()

	if err := f.runner().Run(f.ctx, run.ID, false); err == nil {
		t.Fatalf("Run = nil, want the run failed\n%s", f.log)
	}
	if got := f.getRun(run.ID); got.State != workflow.RunFailed || !strings.Contains(got.Error, "API Error: 500") {
		t.Errorf("run = %+v, want failed with the API error", got)
	}
	if reqs := f.exec.requests(); len(reqs) != 1 {
		t.Errorf("exec calls = %d, want no resume", len(reqs))
	}
}

func TestUsageLimitWake(t *testing.T) {
	now := time.Date(2026, 11, 22, 1, 0, 0, 0, time.UTC)
	reset := now.Add(2 * time.Hour)
	var r Runner
	if got, want := r.usageLimitWake(reset, now), reset.Add(DefaultUsageLimitGrace); !got.Equal(want) {
		t.Errorf("wake with a reset time = %v, want %v", got, want)
	}
	if got, want := r.usageLimitWake(time.Time{}, now), now.Add(DefaultUsageLimitFallback); !got.Equal(want) {
		t.Errorf("wake without a reset time = %v, want %v", got, want)
	}
	// A reset already past (a runner resumed after the window) wakes at
	// once rather than waiting out the fallback.
	past := now.Add(-time.Hour)
	if got := r.usageLimitWake(past, now); got.After(now) {
		t.Errorf("wake for a past reset = %v, want no later than now %v", got, now)
	}
}
