package api_test

import (
	"slices"
	"testing"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/workflow"
)

// The API declares the domain's enums again. This catches the domain
// gaining or renaming a value the API doesn't have.
func TestEnumsCoverTheDomain(t *testing.T) {
	states := api.RunState("").Values()
	for _, s := range []workflow.RunState{
		workflow.RunPending, workflow.RunRunning, workflow.RunWaitingReview, workflow.RunPaused,
		workflow.RunDone, workflow.RunFailed, workflow.RunCancelled,
	} {
		if !slices.Contains(states, string(s)) {
			t.Errorf("run state %q is not in the API", s)
		}
	}
	kinds := api.StepKind("").Values()
	for _, k := range []workflow.StepKind{workflow.StepAgent, workflow.StepGate} {
		if !slices.Contains(kinds, string(k)) {
			t.Errorf("step kind %q is not in the API", k)
		}
	}
	// SessionUnknown is left out on purpose: the daemon owns its sessions.
	statuses := api.Status("").Values()
	for _, s := range []task.SessionStatus{
		task.SessionStarting, task.SessionWorking, task.SessionIdle, task.SessionBlocked, task.SessionEnded,
	} {
		if !slices.Contains(statuses, string(s)) {
			t.Errorf("session status %q is not in the API", s)
		}
	}
}
