package tui

// How a transcript reads in the chat view: one block of lines per item,
// kept until the item or the width changes, so a long conversation costs
// only what changed.
// TODO(owner): tool output, file diffs, folding and rendering only what is
// on screen are part 2 of tend task #334.

import (
	"encoding/json"
	"strings"
	"unicode"

	"charm.land/glamour/v2"
	glamourstyles "charm.land/glamour/v2/styles"
	"github.com/charmbracelet/x/ansi"

	"github.com/jwstover/tend/internal/api"
)

// thinkingLines is how much of a thought is shown.
const thinkingLines = 6

type chatBlock struct {
	text, data, status string
	lines              []string
}

// chatCache holds the rendered blocks, by item id, for one width. It is a
// map and a renderer, so copies of the app share it; it is only touched
// from Update and View's caller.
type chatCache struct {
	width    int
	renderer *glamour.TermRenderer
	blocks   map[string]chatBlock
	messages map[string]chatMessage // parsed other items
}

func newChatCache(width int) *chatCache {
	// A chat keeps the agent's line breaks, where a task body reflows.
	r, _ := glamour.NewTermRenderer(
		glamour.WithStandardStyle(glamourstyles.DarkStyle),
		glamour.WithWordWrap(max(width, 10)),
		glamour.WithPreservedNewLines(),
	)
	return &chatCache{width: width, renderer: r, blocks: map[string]chatBlock{}, messages: map[string]chatMessage{}}
}

// lines renders the conversation. A blank line separates blocks, except
// between tool calls.
func (c *chatCache) lines(s Styles, items []api.TranscriptItem) []string {
	// A call's result is its own item; the call's line says how it ended.
	ended := map[string]string{}
	for _, it := range items {
		if it.Kind == api.TranscriptToolResult {
			ended[it.ToolCallID] = itemStatus(it)
		}
	}
	var out []string
	var last api.TranscriptKind
	for _, it := range items {
		status := ""
		if it.Kind == api.TranscriptToolCall {
			if status = ended[it.ToolCallID]; status == "" {
				status = itemStatus(it)
			}
		}
		b, ok := c.blocks[it.ID]
		if !ok || b.text != it.Text || b.data != string(it.Data) || b.status != status {
			b = chatBlock{text: it.Text, data: string(it.Data), status: status, lines: c.render(s, it, status)}
			c.blocks[it.ID] = b
		}
		if len(b.lines) == 0 {
			continue
		}
		if len(out) > 0 && (it.Kind != api.TranscriptToolCall || last != api.TranscriptToolCall) {
			out = append(out, "")
		}
		out = append(out, b.lines...)
		last = it.Kind
	}
	return out
}

func itemStatus(it api.TranscriptItem) string {
	var d struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(it.Data, &d)
	return d.Status
}

func (c *chatCache) render(s Styles, it api.TranscriptItem, status string) []string {
	switch it.Kind {
	case api.TranscriptUserMessage:
		return prefixed(wrapText(it.Text, c.width-2), s.Accent.Bold(true).Render("› "), "  ", s.Title.Render)
	case api.TranscriptAgentText:
		return c.markdown(it.Text)
	case api.TranscriptThinking:
		lines := wrapText(strings.TrimSpace(it.Text), c.width-2)
		if len(lines) > thinkingLines {
			lines = append(lines[:thinkingLines], s.Glyphs.Ellipsis)
		}
		return prefixed(lines, s.Muted.Render("✻ "), "  ", s.Muted.Render)
	case api.TranscriptToolCall:
		title := oneLine(it.Text)
		if title == "" {
			title = oneLine(it.ToolName)
		}
		line := s.Muted.Render("⚙ ") + s.Dimmed.Render(truncTail(title, max(c.width-18, 10), s.Glyphs.Ellipsis))
		switch status {
		case "completed":
			line += s.CheckDone.Render("  ✓")
		case "failed":
			line += chatAlert(s).Render("  ✗ failed")
		default:
			line += s.Muted.Render("  " + s.Glyphs.Ellipsis)
		}
		return []string{line}
	case api.TranscriptPlan:
		var plan struct {
			Entries []struct {
				Content string `json:"content"`
				Status  string `json:"status"`
			} `json:"entries"`
		}
		if json.Unmarshal(it.Data, &plan) != nil || len(plan.Entries) == 0 {
			return nil
		}
		out := []string{s.SubHeader.Render("PLAN")}
		for _, e := range plan.Entries {
			mark := "○"
			switch e.Status {
			case "completed":
				mark = "✓"
			case "in_progress":
				mark = "◐"
			}
			out = append(out, "  "+s.Muted.Render(mark)+" "+
				s.Dimmed.Render(truncTail(oneLine(e.Content), max(c.width-6, 10), s.Glyphs.Ellipsis)))
		}
		return out
	}
	// Usage, results and everything kept only for the record.
	return nil
}

func (c *chatCache) markdown(text string) []string {
	text = sanitize(text)
	out := text
	if c.renderer != nil {
		if rendered, err := c.renderer.Render(text); err == nil {
			out = rendered
		}
	}
	lines := strings.Split(out, "\n")
	for len(lines) > 0 && strings.TrimSpace(ansi.Strip(lines[0])) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(ansi.Strip(lines[len(lines)-1])) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// sanitize takes out of an agent's text whatever would drive the terminal:
// escape sequences and control characters.
func sanitize(s string) string {
	s = strings.ReplaceAll(ansi.Strip(s), "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func oneLine(s string) string { return strings.Join(strings.Fields(sanitize(s)), " ") }

func wrapText(s string, width int) []string {
	s = sanitize(s)
	if s == "" {
		return nil
	}
	return strings.Split(ansi.Wrap(s, max(width, 10), ""), "\n")
}

func prefixed(lines []string, first, rest string, render func(...string) string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		prefix := rest
		if i == 0 {
			prefix = first
		}
		out[i] = prefix + render(l)
	}
	return out
}
