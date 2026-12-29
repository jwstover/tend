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
)

type toolContent struct {
	Type    string  `json:"type"`
	Path    string  `json:"path"`
	OldText *string `json:"oldText"`
	NewText *string `json:"newText"`
	Content *struct {
		Text string `json:"text"`
	} `json:"content"`
}

type toolCall struct {
	ToolCallID string          `json:"toolCallId"`
	RawInput   json.RawMessage `json:"rawInput"`
	Content    []toolContent   `json:"content"`
	Locations  []struct {
		Path string `json:"path"`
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

// permissionDetail is the request in plain lines: the command or input, and
// for an edit each file with what goes out and what comes in.
func permissionDetail(p task.SessionPermission, items []api.TranscriptItem) []string {
	call := permissionCall(p, items)
	if call.ToolCallID != "" {
		for _, it := range slices.Backward(items) {
			if it.Kind != api.TranscriptToolCall || it.ToolCallID != call.ToolCallID {
				continue
			}
			var d struct {
				Content []toolContent `json:"content"`
			}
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

	var diffs, notes []string
	seen := map[string]bool{}
	for _, c := range call.Content {
		switch {
		case c.Type == "diff":
			seen[c.Path] = true
			diffs = append(diffs, c.Path)
			if c.OldText != nil {
				diffs = append(diffs, marked("- ", *c.OldText)...)
			}
			if c.NewText != nil {
				diffs = append(diffs, marked("+ ", *c.NewText)...)
			}
		case c.Content != nil && c.Content.Text != "" &&
			!bytes.Contains(call.RawInput, []byte(c.Content.Text)):
			// A note the input does not already say.
			notes = append(notes, strings.Split(c.Content.Text, "\n")...)
		}
	}
	var out []string
	// An edit's input repeats its diff.
	if len(diffs) == 0 {
		out = inputLines(call.RawInput)
		for _, l := range call.Locations {
			if !seen[l.Path] && !strings.Contains(strings.Join(out, "\n"), l.Path) {
				out = append(out, l.Path)
			}
		}
	}
	return append(append(out, notes...), diffs...)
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
