package runner

import (
	"strconv"

	"github.com/jwstover/tend/internal/telemetry"
	"github.com/jwstover/tend/internal/usage"
	"github.com/jwstover/tend/internal/workflow"
)

// StepEvent maps a decoded OTLP event onto the domain type, promoting the
// attributes tend queries on and keeping every raw one. Numbers are parsed
// leniently: an attribute that is not one reads as 0.
func StepEvent(stepRunID int64, ev telemetry.Event) workflow.StepEvent {
	a := ev.Attributes
	first := func(keys ...string) string {
		for _, k := range keys {
			if v := a[k]; v != "" {
				return v
			}
		}
		return ""
	}
	return workflow.StepEvent{
		StepRunID: stepRunID, Name: ev.Name,
		SessionID: a["session.id"], Model: a["model"], QuerySource: a["query_source"],
		AgentName:     first("agent.name", "agent_name"),
		SkillName:     first("skill.name", "skill_name"),
		MCPServerName: first("mcp_server.name", "mcp_server_name"),
		Tokens: usage.Tokens{
			Input: attrInt(a["input_tokens"]), Output: attrInt(a["output_tokens"]),
			CacheRead: attrInt(a["cache_read_tokens"]), CacheCreation: attrInt(a["cache_creation_tokens"]),
		},
		CostUSD:    attrFloat(a["cost_usd"]),
		DurationMS: attrInt(a["duration_ms"]),
		StatusCode: attrInt(a["status_code"]),
		Attributes: a, OccurredAt: ev.Time,
	}
}

func attrFloat(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func attrInt(s string) int64 {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	return int64(attrFloat(s))
}
