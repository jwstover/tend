package transcript

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/jwstover/tend/internal/api"
)

// A transcript as plain lines, for `tend workflow logs` (tend task #335):
// what was asked, what the agent said and the tools it called.

// IsPath reports whether path is a transcript's.
func IsPath(path string) bool { return strings.HasSuffix(filepath.Dir(path), dirSuffix) }

// Renderer turns a transcript's lines into display lines, fed in order.
type Renderer struct {
	// shown is how much of each item's text has been printed, since a
	// later line can replace an earlier one.
	shown map[string]int
}

// Line renders one saved line; most items show nothing.
func (r *Renderer) Line(line []byte) []string {
	var item api.TranscriptItem
	if json.Unmarshal(bytes.TrimSpace(line), &item) != nil {
		return nil
	}
	if r.shown == nil {
		r.shown = map[string]int{}
	}
	done, seen := r.shown[item.ID]
	switch item.Kind {
	case api.TranscriptUserMessage, api.TranscriptAgentText:
		if len(item.Text) <= done {
			return nil
		}
		r.shown[item.ID] = len(item.Text)
		text := strings.Trim(item.Text[done:], "\n")
		if text == "" {
			return nil
		}
		lines := strings.Split(text, "\n")
		if item.Kind == api.TranscriptUserMessage {
			for i := range lines {
				lines[i] = "> " + lines[i]
			}
		}
		return lines
	case api.TranscriptToolCall:
		if seen {
			return nil
		}
		var data struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(item.Data, &data)
		what := item.Text
		// The input says more than the agent's title for the call does.
		var in struct {
			Command string `json:"command"`
			Path    string `json:"file_path"`
		}
		if json.Unmarshal(item.Input, &in) == nil && in.Command+in.Path != "" {
			what = in.Command + in.Path
		} else if data.Status == "pending" {
			// The input may not have arrived: wait for a line that has it.
			return nil
		}
		r.shown[item.ID] = 0
		what = strings.Join(strings.Fields(what), " ")
		if rs := []rune(what); len(rs) > 72 {
			what = string(rs[:71]) + "…"
		}
		out := "⚙ " + item.ToolName
		switch {
		case item.ToolName == "":
			out = "⚙ " + what
		case what != "" && what != item.ToolName:
			out += ": " + what
		}
		return []string{out}
	}
	return nil
}
