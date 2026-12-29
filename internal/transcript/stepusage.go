package transcript

// What a workflow step run used, read from the conversations of its
// sessions (tend task #335). They are put into the shape of claude's
// stream-json log, which `claude -p` steps wrote, so that one tally
// (usage.ParseStepLog) reads a step run however it ran.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/usage"
)

// StepSession is one session that ran a step run.
type StepSession struct {
	// Path is its transcript.
	Path string
	// ExternalID is the agent's id for the conversation. Sessions with the
	// same one went on with it, so their price is not added up.
	ExternalID string
	// Adopted says the conversation is one `claude -p` began, whose earlier
	// turns are in the step's log.
	Adopted bool
}

// StepUsage tallies a step run. log is the step run's log path: the
// stream-json log `claude -p` wrote, or for a step run over ACP one of its
// transcripts, or "". ok is false when there is nothing to read.
func StepUsage(log string, sessions []StepSession) (u usage.StreamUsage, ok bool, err error) {
	logSession := ""
	for _, s := range sessions {
		if s.Path == log {
			log = ""
		}
		if s.Adopted && logSession == "" {
			logSession = s.ExternalID
		}
	}
	var order []string
	streams := map[string]*bytes.Buffer{}
	stream := func(session string) *bytes.Buffer {
		if streams[session] == nil {
			streams[session] = &bytes.Buffer{}
			order = append(order, session)
		}
		return streams[session]
	}
	if log != "" {
		b, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return u, false, fmt.Errorf("reading the step log: %w", err)
		}
		if len(b) > 0 {
			s := stream(logSession)
			s.Write(b)
			s.WriteByte('\n')
		}
	}
	for _, sess := range sessions {
		f, err := os.Open(sess.Path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return u, false, fmt.Errorf("reading a transcript: %w", err)
		}
		err = asStream(stream(sess.ExternalID), f)
		_ = f.Close()
		if err != nil {
			return u, false, fmt.Errorf("reading %s: %w", sess.Path, err)
		}
	}
	for _, session := range order {
		one, err := usage.ParseStepLog(streams[session])
		if err != nil {
			return u, false, err
		}
		u = addUsage(u, one)
		ok = true
	}
	return u, ok, nil
}

// asStream writes what a transcript says of usage and tool calls as
// stream-json lines.
func asStream(w *bytes.Buffer, r io.Reader) error {
	var ids []string
	items := map[string]api.TranscriptItem{}
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		var item api.TranscriptItem
		// A line being written has no end yet.
		if err == nil && json.Unmarshal(line, &item) == nil {
			if _, seen := items[item.ID]; !seen {
				ids = append(ids, item.ID)
			}
			items[item.ID] = item // a later line replaces the earlier one
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}

	line := func(v any) {
		if b, err := json.Marshal(v); err == nil {
			w.Write(b)
			w.WriteByte('\n')
		}
	}
	var turns []json.RawMessage // an agent's answers to prompts
	raw := false                // claude reported its own results
	for _, id := range ids {
		item := items[id]
		switch item.Kind {
		case api.TranscriptToolCall:
			var data struct {
				Meta struct {
					ClaudeCode struct {
						Parent string `json:"parentToolUseId"`
					} `json:"claudeCode"`
				} `json:"_meta"`
			}
			_ = json.Unmarshal(item.Data, &data)
			event := map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
				map[string]any{"type": "tool_use", "name": item.ToolName, "id": item.ToolCallID},
			}}}
			if p := data.Meta.ClaudeCode.Parent; p != "" {
				event["parent_tool_use_id"] = p
			}
			line(event)
		case api.TranscriptToolResult:
			content := item.Text
			if content == "" {
				content = outputText(item.Output)
			}
			line(map[string]any{"type": "user", "message": map[string]any{"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": item.ToolCallID, "content": content},
			}}})
		case api.TranscriptUsage:
			turns = append(turns, item.Data)
		case api.TranscriptOther:
			var m struct {
				Method string `json:"method"`
				Params struct {
					Message json.RawMessage `json:"message"`
				} `json:"params"`
			}
			if json.Unmarshal(item.Data, &m) == nil && m.Method == "_claude/sdkMessage" {
				raw = true
				var one bytes.Buffer
				if json.Compact(&one, m.Params.Message) == nil {
					w.Write(one.Bytes())
					w.WriteByte('\n')
				}
			}
		}
	}
	if !raw {
		turnResults(line, turns)
	}
	return nil
}

// turnResults makes result events of the answers to prompts, for an agent
// that reports nothing else: tokens, and no price.
func turnResults(line func(any), turns []json.RawMessage) {
	models := map[string]map[string]int64{}
	for _, data := range turns {
		var t struct {
			StopReason string `json:"stopReason"`
			Usage      struct {
				Input      int64 `json:"inputTokens"`
				Output     int64 `json:"outputTokens"`
				CacheRead  int64 `json:"cachedReadTokens"`
				CacheWrite int64 `json:"cachedWriteTokens"`
			} `json:"usage"`
			Meta struct {
				Quota struct {
					Models []struct {
						Model string `json:"model"`
						Count struct {
							Input      int64 `json:"inputTokens"`
							CacheRead  int64 `json:"cachedInputTokens"`
							CacheWrite int64 `json:"cachedWriteTokens"`
							Output     int64 `json:"outputTokens"`
						} `json:"token_count"`
					} `json:"model_usage"`
				} `json:"quota"`
			} `json:"_meta"`
		}
		// A usage_update, which says how full the context is, has no stop
		// reason.
		if json.Unmarshal(data, &t) != nil || t.StopReason == "" {
			continue
		}
		for _, m := range t.Meta.Quota.Models {
			if models[m.Model] == nil {
				models[m.Model] = map[string]int64{}
			}
			models[m.Model]["inputTokens"] += m.Count.Input
			models[m.Model]["outputTokens"] += m.Count.Output
			models[m.Model]["cacheReadInputTokens"] += m.Count.CacheRead
			models[m.Model]["cacheCreationInputTokens"] += m.Count.CacheWrite
		}
		line(map[string]any{
			"type": "result", "subtype": t.StopReason, "num_turns": 1,
			"usage": map[string]int64{
				"input_tokens": t.Usage.Input, "output_tokens": t.Usage.Output,
				"cache_read_input_tokens": t.Usage.CacheRead, "cache_creation_input_tokens": t.Usage.CacheWrite,
			},
			"modelUsage": models,
		})
	}
}

// outputText is the text of a tool's output, to measure what it put into the
// context.
func outputText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// addUsage is two conversations of one step run, the second the later.
func addUsage(a, b usage.StreamUsage) usage.StreamUsage {
	a.Results += b.Results
	a.Turns += b.Turns
	a.DurationMS += b.DurationMS
	a.APIDurationMS += b.APIDurationMS
	a.CostUSD += b.CostUSD
	a.InputTokens += b.InputTokens
	a.OutputTokens += b.OutputTokens
	a.CacheCreationTokens += b.CacheCreationTokens
	a.CacheReadTokens += b.CacheReadTokens
	a.PermissionDenials += b.PermissionDenials
	if b.Results > 0 {
		a.Subtype, a.IsError = b.Subtype, b.IsError
	}
	a.SubagentsSpawned += b.SubagentsSpawned
	byType := maps.Clone(a.SubagentsByType)
	for name, n := range b.SubagentsByType {
		if byType == nil {
			byType = map[string]int{}
		}
		byType[name] += n
	}
	a.SubagentsByType = byType
	models := maps.Clone(a.Models)
	for name, m := range b.Models {
		if models == nil {
			models = map[string]usage.ModelUsage{}
		}
		have := models[name]
		have.InputTokens += m.InputTokens
		have.OutputTokens += m.OutputTokens
		have.CacheReadTokens += m.CacheReadTokens
		have.CacheCreationTokens += m.CacheCreationTokens
		have.CostUSD += m.CostUSD
		models[name] = have
	}
	a.Models = models
	a.ToolCalls = addTools(a.ToolCalls, b.ToolCalls)
	a.SubagentToolCalls = addTools(a.SubagentToolCalls, b.SubagentToolCalls)
	return a
}

func addTools(a, b []usage.ToolUsage) []usage.ToolUsage {
	out := slices.Clone(a)
	for _, t := range b {
		i := slices.IndexFunc(out, func(o usage.ToolUsage) bool { return o.Name == t.Name })
		if i < 0 {
			out = append(out, t)
			continue
		}
		out[i].Calls += t.Calls
		out[i].ResultBytes += t.ResultBytes
	}
	slices.SortStableFunc(out, func(x, y usage.ToolUsage) int { return y.Calls - x.Calls })
	return out
}
