package workflow

import (
	"slices"
	"strconv"
)

// The agents a step can run on: the names internal/acpagent knows them by.
// workflow does no I/O, so whether one is installed is for the caller to
// find out.
const (
	AgentClaude = "claude"
	AgentCodex  = "codex"
)

// Agents lists them, the default first.
func Agents() []string { return []string{AgentClaude, AgentCodex} }

// AgentOrDefault is the agent a step or step run runs on: Claude when none
// is said, as every step did before there was a choice.
func AgentOrDefault(agent string) string {
	if agent == "" {
		return AgentClaude
	}
	return agent
}

// PermissionModes are the modes a step on agent can be given, besides "" to
// inherit the agent's own setting. An unknown agent has none.
func PermissionModes(agent string) []string {
	switch AgentOrDefault(agent) {
	case AgentClaude:
		return []string{"default", "acceptEdits", "bypassPermissions", "plan"}
	case AgentCodex:
		return []string{"read-only", "workspace-write", "agent", "agent-full-access"}
	}
	return nil
}

// SupportsMode reports whether mode can be set on a step on agent. "auto" is
// Claude's own word for a mode its adapter has too.
func SupportsMode(agent, mode string) bool {
	return mode == "" || slices.Contains(PermissionModes(agent), mode) ||
		AgentOrDefault(agent) == AgentClaude && mode == "auto"
}

// SupportsAdvisor reports whether agent has an advisor model.
func SupportsAdvisor(agent string) bool { return AgentOrDefault(agent) == AgentClaude }

// claudeModels are the names only Claude's models go by.
var claudeModels = []string{"opus", "sonnet", "haiku", "fable"}

// SupportsModel reports whether model can be one of agent's. Only the
// obvious mistake is caught: a Claude alias on another agent.
func SupportsModel(agent, model string) bool {
	return AgentOrDefault(agent) == AgentClaude || !slices.Contains(claudeModels, model)
}

// SettingProblems lists what of a step's settings its agent does not have.
func SettingProblems(st Step) []string {
	if st.Kind != StepAgent {
		return nil
	}
	agent := AgentOrDefault(st.Agent)
	if !slices.Contains(Agents(), agent) {
		return []string{"unknown agent " + strconv.Quote(agent)}
	}
	var out []string
	if !SupportsModel(agent, st.Model) {
		out = append(out, agent+" has no model "+strconv.Quote(st.Model))
	}
	if !SupportsMode(agent, st.PermissionMode) {
		out = append(out, agent+" has no permission mode "+strconv.Quote(st.PermissionMode))
	}
	if st.AdvisorModel != "" && !SupportsAdvisor(agent) {
		out = append(out, agent+" has no advisor model")
	}
	return out
}

// AgentProblems warns of the steps whose agent cannot be run here:
// unavailable says why for an agent that cannot, and is empty for one that
// can.
func AgentProblems(steps []Step, unavailable map[string]string) []Problem {
	var out []Problem
	for _, st := range steps {
		if why := unavailable[AgentOrDefault(st.Agent)]; st.Kind == StepAgent && why != "" {
			out = append(out, Problem{StepID: st.ID, Step: st.Name, Msg: why})
		}
	}
	return out
}
