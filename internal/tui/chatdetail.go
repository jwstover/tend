package tui

// What a permission request is asking to do. The stored request carries only
// the tool's raw input, which for some calls is nothing (Codex's edits), so
// the rest comes from the transcript: the request as the agent sent it, and
// the tool call it is about.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/vcs"
)

type toolContent struct {
	Type    string  `json:"type"`
	Path    string  `json:"path"`
	OldText *string `json:"oldText"`
	NewText *string `json:"newText"`
	Content *struct {
		Text string `json:"text"`
	} `json:"content"`
	// Meta of a diff says what happened to the file, from an agent that
	// sends the whole of it.
	Meta struct {
		Kind string `json:"kind"`
	} `json:"_meta"`
}

type toolCall struct {
	ToolCallID string          `json:"toolCallId"`
	RawInput   json.RawMessage `json:"rawInput"`
	Content    []toolContent   `json:"content"`
	Locations  []struct {
		Path string `json:"path"`
		Line int    `json:"line"`
	} `json:"locations"`
}

// permissionCall finds the request in the conversation: the newest one with
// its id from the same agent process.
func permissionCall(p task.SessionPermission, items []api.TranscriptItem) (call toolCall) {
	for _, it := range slices.Backward(items) {
		if it.Kind != api.TranscriptOther || !strings.HasPrefix(it.ID, p.Holder+":") {
			continue
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ToolCall toolCall `json:"toolCall"`
			} `json:"params"`
		}
		if json.Unmarshal(it.Data, &m) != nil || m.Method != "session/request_permission" {
			continue
		}
		var id bytes.Buffer
		if json.Compact(&id, m.ID) != nil || id.String() != p.RPCID {
			continue
		}
		return m.Params.ToolCall
	}
	return call
}

// permissionDetail is what a request asks to do: the command or input in
// plain lines, or for an edit each file's diff.
func (c *chatCache) permissionDetail(p task.SessionPermission, items []api.TranscriptItem) (out []string, diffs []vcs.File) {
	// The request as the agent sent it does not change once found.
	call, ok := c.requests[p.ID]
	if !ok {
		if call = permissionCall(p, items); call.ToolCallID != "" {
			c.requests[p.ID] = call
		}
	}
	if call.ToolCallID != "" {
		for _, it := range slices.Backward(items) {
			if it.Kind != api.TranscriptToolCall || it.ToolCallID != call.ToolCallID {
				continue
			}
			var d callData
			_ = json.Unmarshal(it.Data, &d)
			if len(call.Content) == 0 {
				call.Content = d.Content
			}
			if len(call.RawInput) == 0 {
				call.RawInput = it.Input
			}
			break
		}
	}
	if len(call.RawInput) == 0 {
		call.RawInput = json.RawMessage(p.Detail)
	}

	var notes []string
	seen := map[string]bool{}
	for _, part := range call.Content {
		switch {
		case part.Type == "diff" && part.NewText != nil:
			seen[part.Path] = true
			start := 0
			if part.Meta.Kind != "" {
				start = 1
			}
			diffs = append(diffs, editDiff(c.relative(part.Path), part.OldText, *part.NewText, start))
		case part.Content != nil && part.Content.Text != "" &&
			!bytes.Contains(call.RawInput, []byte(part.Content.Text)):
			// A note the input does not already say.
			notes = append(notes, strings.Split(part.Content.Text, "\n")...)
		}
	}
	// An edit's input repeats its diff.
	if len(diffs) == 0 {
		out = inputLines(call.RawInput)
		for _, l := range call.Locations {
			if !seen[l.Path] && !strings.Contains(strings.Join(out, "\n"), l.Path) {
				out = append(out, l.Path)
			}
		}
	}
	return append(out, notes...), diffs
}

func marked(mark, text string) []string {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i := range lines {
		lines[i] = mark + lines[i]
	}
	return lines
}

// inputLines is a tool's input: a command as a command, anything else a
// line per field.
func inputLines(raw json.RawMessage) []string {
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil {
		if s := strings.TrimSpace(string(raw)); s != "" && s != "null" {
			return strings.Split(s, "\n")
		}
		return nil
	}
	var out []string
	if command, ok := fields["command"].(string); ok {
		out = marked("$ ", command)
		delete(fields, "command")
	}
	var names []string
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		value, ok := fields[name].(string)
		if !ok {
			b, err := json.Marshal(fields[name])
			if err != nil {
				continue
			}
			value = string(b)
		}
		out = append(out, strings.Split(fmt.Sprintf("%s: %s", name, value), "\n")...)
	}
	return out
}
