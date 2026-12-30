package sessionhost

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/acp"
	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/workflow"
)

// A claude step is made with its model and advisor, as `claude -p` was given
// them, and its model is not then set as a config option, where a full id is
// answered with another name.
func TestClaudeStepIsMadeWithItsModel(t *testing.T) {
	claude := acpagent.All(acpagent.Machine{})[workflow.AgentClaude]
	step := &workflow.StepRun{ID: 1, Model: "claude-haiku-5-5", AdvisorModel: "opus"}
	s := setup{agent: claude, step: step}
	params := acp.Setup{MCPServers: []acp.MCPServer{{}}, Meta: claude.Meta()}
	stepParams(&params, s)

	options := params.Meta["claudeCode"].(map[string]any)["options"].(map[string]any)
	if options["model"] != step.Model {
		t.Errorf("model = %v, want %s", options["model"], step.Model)
	}
	if got := options["extraArgs"].(map[string]any)["advisor"]; got != "opus" {
		t.Errorf("advisor = %v", got)
	}
	d := &driver{setup: s}
	if !d.createdWith("", step.Model) || d.createdWith("opus", step.Model) {
		t.Error("only the step's own model is the one it was made with")
	}
}

// A host that has stopped fails no step, though it can run none: the runner
// hears that it was stopped too.
func TestAStoppedHostFailsNoStep(t *testing.T) {
	h := New(Config{})
	h.cancel()
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(runner.ErrDetach)
	_, err := h.Steps().Run(ctx, runner.StepExec{})
	if !errors.Is(err, context.Canceled) || errors.Is(err, runner.ErrCannotRun) {
		t.Errorf("error = %v, want the runner's own end", err)
	}
}

// A tool call refused in a turn the agent took by itself counts, however
// many it takes after.
func TestDenialsOfOwnTurnsAddUp(t *testing.T) {
	c := newConversation()
	c.rejected = 1
	c.ownTurnDone("completed")
	c.rejected = 0
	c.ownTurnDone("completed")
	if c.own.Denials != 1 {
		t.Errorf("denials = %d, want 1", c.own.Denials)
	}
}

// Which failures of a prompt are worth waiting out, with the error data the
// two adapters send.
func TestUsageLimit(t *testing.T) {
	reset := time.Date(2026, 12, 30, 17, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, data string
		code       int
		limited    bool
		resetsAt   time.Time
	}{
		{"claude's plan", `{"poolId":"plan","meterId":"five_hour","resetsAt":"2026-12-30T17:00:00.000Z","errorKind":"rate_limit","rateLimit":{"status":"rejected"}}`, acp.CodeQuotaExceeded, true, reset},
		{"claude's burst of requests", `{"errorKind":"rate_limit"}`, -32603, true, time.Time{}},
		{"codex's plan", `{"poolId":"codex","meterId":"primary","resetsAt":"2026-12-30T17:00:00Z"}`, acp.CodeQuotaExceeded, true, reset},
		{"codex's credits", `{"poolId":"credits"}`, acp.CodeQuotaExceeded, false, time.Time{}},
		{"codex's spend limit", ``, acp.CodeQuotaExceeded, false, time.Time{}},
		{"another error", `{"errorKind":"server_error"}`, -32603, false, time.Time{}},
	} {
		got := usageLimit(&acp.Error{Code: tc.code, Data: json.RawMessage(tc.data)})
		if (got != nil) != tc.limited || got != nil && !got.ResetsAt.Equal(tc.resetsAt) {
			t.Errorf("%s: %+v, want limited %v until %v", tc.name, got, tc.limited, tc.resetsAt)
		}
	}
}

// A turn claude took by itself has no request to fail; its result says so.
func TestOwnTurnCutOffByAUsageLimit(t *testing.T) {
	c := newConversation()
	c.result = &sdkResult{Result: "You've hit your limit", APIErrorStatus: 429}
	c.ownTurnDone(acp.TaskFailed)
	if c.own.UsageLimit == nil {
		t.Error("not seen as a usage limit")
	}
}
