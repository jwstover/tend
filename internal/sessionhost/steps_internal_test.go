package sessionhost

import (
	"context"
	"errors"
	"testing"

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
