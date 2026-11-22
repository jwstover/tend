package sessionhost_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/runner"
)

func limitedUntil(at time.Time) string {
	return `limited {"poolId":"plan","resetsAt":"` + at.UTC().Format(time.RFC3339) + `"}`
}

// A step the usage limit cut off goes on in its own session after the reset.
func TestStepGoesOnAfterAUsageLimit(t *testing.T) {
	r := newRig(t, "")
	prompt := limitedUntil(time.Now().Add(-time.Hour))
	run := r.startRun(nil, prompt)
	r.runState(run, api.RunDone)
	want(t, "prompts", r.did("prompts.txt"), prompt, runner.UsageLimitResumePrompt)
	if opened := r.did("opened.txt"); len(opened) != 1 {
		t.Errorf("sessions opened = %q, want the step's own only", opened)
	}
	r.released()
}

// A limit that names no reset, as a spend limit does, fails the run.
func TestStepFailsOnALimitWithoutAReset(t *testing.T) {
	r := newRig(t, "")
	run := r.startRun(nil, `limited {"poolId":"credits"}`)
	got := r.runState(run, api.RunFailed)
	if !strings.Contains(got.Run.Error, "limit reached") {
		t.Errorf("error = %q", got.Run.Error)
	}
}

// A daemon killed while a step waits for the reset leaves it waiting, and a
// cancel then ends the wait and the session.
func TestUsageLimitWaitOutlivesTheDaemon(t *testing.T) {
	r := newRig(t, "")
	prompt := limitedUntil(time.Now().Add(time.Hour))
	run := r.startRun(nil, prompt)
	sess := r.stepSession(run)
	r.sent(prompt)
	r.status(sess.ID, api.StatusIdle)
	r.kill()
	r.revive()
	time.Sleep(3 * time.Second) // past the settling of a finished turn
	if got := r.run(run).Run; got.State != api.RunRunning {
		t.Fatalf("run after the restart = %+v, want running", got)
	}
	want(t, "prompts", r.did("prompts.txt"), prompt)
	r.must(api.MethodRunCancel, api.RunActionParams{RequestID: daemonclient.NewRequestID(), RunID: run}, nil)
	r.runState(run, api.RunCancelled)
	r.released()
}
