package tui

// How a transcript reads in the chat view: a list of blocks, one per thing
// said or done. A block is rendered when it first comes on screen and kept
// until what it shows changes, so a long conversation costs what is looked
// at, not what is in it (chatscroll.go).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"charm.land/glamour/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/vcs"
)

const (
	// thinkingLines is how much of a thought is shown.
	thinkingLines = 6
	// How much of a folded tool call shows: the end of a command's output,
	// more of it when it failed, the start of an edit.
	foldedOutput = 5
	foldedFailed = 8
	foldedDiff   = 16
	// openLines caps an unfolded call.
	openLines = 2000
	// pieceBytes is how much of a reply still being written is rendered at
	// once.
	pieceBytes = 2 << 10
)

// chatEntry is one block of the conversation.
type chatEntry struct {
	id  string
	gap bool // a blank line above it

	item   *api.TranscriptItem
	result *api.TranscriptItem // of a tool call that has ended
	live   string              // what a command has written in pieces
	// stopped and background are of the command a tool call started.
	stopped, background bool

	perm *task.SessionPermission
}

func (e chatEntry) tool() bool { return e.item != nil && e.item.Kind == api.TranscriptToolCall }

// chatBlock is a rendered entry, with what it was rendered from.
type chatBlock struct {
	text                string
	data, result        []byte
	output              string // of the result
	live                int
	stopped, background bool
	open, selected      bool
	lines               []string
}

// chatCache holds the rendered blocks for one width and background. It is maps and a
// renderer, so copies of the app share it.
type chatCache struct {
	width    int
	dark     bool // the terminal background it was rendered for
	cwd      string
	renderer *glamour.TermRenderer
	blocks   map[string]chatBlock
	messages map[string]chatMessage // parsed other items
	requests map[int64]toolCall     // by permission id
	pieces   map[string][]string    // rendered pieces of replies being written
	renders  int                    // blocks rendered, for the tests
}

func newChatCache(width int, isDark bool) *chatCache {
	// A chat keeps the agent's line breaks, where a task body reflows.
	r, _ := glamour.NewTermRenderer(
		glamour.WithStyles(bodyStyle(isDark)),
		glamour.WithWordWrap(max(width, 10)),
		glamour.WithPreservedNewLines(),
	)
	return &chatCache{
		width: width, dark: isDark, renderer: r, blocks: map[string]chatBlock{},
		messages: map[string]chatMessage{}, requests: map[int64]toolCall{}, pieces: map[string][]string{},
	}
}

// entries lists the conversation's blocks. It renders nothing.
func (c *chatCache) entries(items []api.TranscriptItem, stopped map[string]bool, running []runningTask) []chatEntry {
	background := map[string]bool{}
	for _, t := range running {
		background[t.toolCall] = !t.turn
	}
	out := make([]chatEntry, 0, len(items))
	calls := map[string]int{}  // item id to its entry
	latest := map[string]int{} // tool call id to its newest entry
	pieces := map[int][]string{}
	var last api.TranscriptKind
	for i := range items {
		it := &items[i]
		switch it.Kind {
		case api.TranscriptUserMessage, api.TranscriptAgentText, api.TranscriptThinking, api.TranscriptPlan,
			api.TranscriptToolCall:
		case api.TranscriptToolResult:
			// Its id is its call's with a suffix.
			if n, ok := calls[strings.TrimSuffix(it.ID, ":result")]; ok {
				out[n].result = it
			}
			continue
		case api.TranscriptOther:
			if m := c.message(*it); m.piece != "" {
				if n, ok := latest[m.toolCall]; ok {
					pieces[n] = append(pieces[n], m.piece)
				}
			}
			continue
		default:
			continue
		}
		e := chatEntry{id: it.ID, item: it}
		e.gap = len(out) > 0 && (it.Kind != api.TranscriptToolCall || last != api.TranscriptToolCall)
		if it.Kind == api.TranscriptToolCall {
			calls[it.ID], latest[it.ToolCallID] = len(out), len(out)
			e.stopped, e.background = stopped[it.ToolCallID], background[it.ToolCallID]
		}
		out = append(out, e)
		last = it.Kind
	}
	for n, p := range pieces {
		out[n].live = strings.Join(p, "")
	}
	return out
}

// block renders one entry, or returns it as last rendered.
func (c *chatCache) block(s Styles, e chatEntry, open, selected bool) []string {
	it := e.item
	var result []byte
	var output string
	if e.result != nil {
		result, output = e.result.Output, e.result.Text
		if result == nil {
			result = e.result.Data
		}
	}
	b, ok := c.blocks[e.id]
	if ok && b.text == it.Text && bytes.Equal(b.data, it.Data) && bytes.Equal(b.result, result) &&
		b.output == output && b.live == len(e.live) && b.stopped == e.stopped &&
		b.background == e.background && b.open == open && b.selected == selected {
		return b.lines
	}
	c.renders++
	b = chatBlock{
		text: it.Text, data: it.Data, result: result, output: output, live: len(e.live),
		stopped: e.stopped, background: e.background, open: open, selected: selected,
	}
	b.lines = c.render(s, e, open, selected)
	c.blocks[e.id] = b
	return b.lines
}

func (c *chatCache) render(s Styles, e chatEntry, open, selected bool) []string {
	it := e.item
	switch it.Kind {
	case api.TranscriptUserMessage:
		return prefixed(wrapText(it.Text, c.width-2), s.Accent.Bold(true).Render("› "), "  ", s.Title.Render)
	case api.TranscriptAgentText:
		if it.Unsaved {
			return c.streaming(it.Text)
		}
		return c.markdown(it.Text)
	case api.TranscriptThinking:
		lines := wrapText(strings.TrimSpace(it.Text), c.width-2)
		if len(lines) > thinkingLines {
			lines = append(lines[:thinkingLines], s.Glyphs.Ellipsis)
		}
		return prefixed(lines, s.Muted.Render("✻ "), "  ", s.Muted.Render)
	case api.TranscriptToolCall:
		return c.tool(s, e, open, selected)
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
	return nil
}

// callData is what the view reads of a tool call's fields.
type callData struct {
	Status    string        `json:"status"`
	Kind      string        `json:"kind"`
	Content   []toolContent `json:"content"`
	Locations []struct {
		Path string `json:"path"`
		Line int    `json:"line"`
	} `json:"locations"`
}

// tool renders a call: its line, then its edits or its output.
func (c *chatCache) tool(s Styles, e chatEntry, open, selected bool) []string {
	it := e.item
	var d callData
	_ = json.Unmarshal(it.Data, &d)
	status := d.Status
	if e.result != nil {
		if ended := itemStatus(*e.result); ended != "" {
			status = ended
		}
	}
	var diffs []vcs.File
	at := map[string]int{} // how many of a path's locations are used
	for _, part := range d.Content {
		if part.Type != "diff" || part.NewText == nil {
			continue
		}
		start := 0
		if part.Meta.Kind != "" {
			start = 1 // the whole file
		}
		seen := 0
		for _, l := range d.Locations {
			if l.Path != part.Path {
				continue
			}
			if seen == at[part.Path] && l.Line > 0 {
				start = l.Line
			}
			seen++
		}
		at[part.Path]++
		diffs = append(diffs, editDiff(c.relative(part.Path), part.OldText, *part.NewText, start))
	}

	output := toolOutput(e, d)
	// What an agent says of an edit that worked repeats the diff.
	if len(diffs) > 0 && status != "failed" {
		output = ""
	}
	count := 0
	if output != "" {
		count = strings.Count(output, "\n") + 1
	}
	shown := 0
	switch {
	case open:
		shown = min(count, openLines)
	case status == "failed":
		shown = min(count, foldedFailed)
	case d.Kind == "execute":
		shown = min(count, foldedOutput)
	}

	title := oneLine(it.Text)
	if title == "" {
		title = oneLine(it.ToolName)
	}
	mark := s.Muted.Render("⚙ ")
	if selected {
		mark = s.Accent.Bold(true).Render("❯ ")
	}
	room := max(c.width-28, 10)
	line := mark + s.Dimmed.Render(truncTail(title, room, s.Glyphs.Ellipsis))
	switch {
	case e.stopped:
		line += s.Muted.Render("  ■ stopped")
	case e.background:
		line += s.Accent.Render("  ▸ running in background")
	case status == "completed":
		line += s.CheckDone.Render("  ✓")
	case status == "failed":
		line += chatAlert(s).Render("  ✗ failed")
	default:
		line += s.Muted.Render("  " + s.Glyphs.Ellipsis)
	}
	if count > 0 && shown == 0 {
		line += s.Muted.Render(fmt.Sprintf("  %d %s", count, plural(count, "line")))
	}
	out := []string{line}
	// A command too long for its line is written out when open.
	if open && ansi.StringWidth(title) > room {
		for _, l := range wrapText(strings.TrimSpace(it.Text), c.width-4) {
			out = append(out, "    "+s.Muted.Render(l))
		}
	}
	limit := foldedDiff
	if open {
		limit = openLines
	}
	out = append(out, editLines(s, diffs, c.width, limit)...)
	if shown == 0 {
		return out
	}
	lines := strings.Split(output, "\n")
	bar := "  " + s.Muted.Render("│ ")
	if more := len(lines) - shown; more > 0 {
		hint := ""
		if !open {
			hint = " — o opens"
		}
		out = append(out, bar+s.Muted.Render(moreLines(s, more, hint)))
	}
	for _, l := range lines[len(lines)-shown:] {
		// What a progress bar overwrote is gone.
		l = strings.TrimRight(l, "\r")
		l = sanitize(l[strings.LastIndexByte(l, '\r')+1:])
		if !open {
			out = append(out, bar+s.Dimmed.Render(truncTail(l, max(c.width-4, 10), s.Glyphs.Ellipsis)))
			continue
		}
		wrapped := wrapText(l, c.width-4)
		if len(wrapped) == 0 {
			wrapped = []string{""}
		}
		for _, w := range wrapped {
			out = append(out, bar+s.Dimmed.Render(w))
		}
	}
	return out
}

func moreLines(s Styles, n int, hint string) string {
	return fmt.Sprintf("%s %d more %s%s", s.Glyphs.Ellipsis, n, plural(n, "line"), hint)
}

// relative is a path as the session's directory sees it.
func (c *chatCache) relative(path string) string {
	if rest, ok := strings.CutPrefix(path, c.cwd+"/"); ok && c.cwd != "" {
		return rest
	}
	return path
}

// toolOutput is what a call gave back, as text. The text blocks of its
// content are whole where an agent sends them; the pieces of a command's
// output may not be. The two are never joined.
func toolOutput(e chatEntry, d callData) string {
	var text string
	var raw json.RawMessage
	if e.result != nil {
		raw, text = e.result.Output, e.result.Text
	}
	if t := contentText(d.Content); t != "" {
		return t
	}
	// Output that came in pieces and after the call ended.
	if len(e.live) > len(text) {
		text = e.live
	}
	if text == "" && raw != nil {
		var s string
		var blocks []toolContent
		var object struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		switch {
		case json.Unmarshal(raw, &s) == nil:
			text = s
		case json.Unmarshal(raw, &blocks) == nil:
			text = contentText(blocks)
		case json.Unmarshal(raw, &object) == nil && len(object.Content) > 0:
			var parts []string
			for _, p := range object.Content {
				parts = append(parts, p.Text)
			}
			text = strings.Join(parts, "\n")
		default:
			var indented bytes.Buffer
			if json.Indent(&indented, raw, "", "  ") == nil {
				text = indented.String()
			}
		}
	}
	return strings.TrimRight(text, "\n")
}

func contentText(content []toolContent) string {
	var parts []string
	for _, part := range content {
		if part.Content != nil && part.Content.Text != "" {
			parts = append(parts, strings.TrimRight(part.Content.Text, "\n"))
		}
	}
	return strings.Join(slices.Clip(parts), "\n")
}

func itemStatus(it api.TranscriptItem) string {
	var d struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(it.Data, &d)
	return d.Status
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

// streaming renders a reply still being written a piece at a time, each
// once, so a long one is not all rendered again for every word added. It is
// rendered whole when it is saved.
func (c *chatCache) streaming(text string) []string {
	var out []string
	start, fenced := 0, false
	for at := 0; at < len(text); {
		end := len(text)
		if i := strings.IndexByte(text[at:], '\n'); i >= 0 {
			end = at + i + 1
		}
		line := strings.TrimSpace(text[at:end])
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
		}
		at = end
		// A piece ends at a blank line outside a code block.
		if line != "" || fenced || at-start < pieceBytes || at == len(text) {
			continue
		}
		piece := text[start:at]
		lines, ok := c.pieces[piece]
		if !ok {
			lines = c.markdown(piece)
			c.pieces[piece] = lines
		}
		out = append(append(out, lines...), "")
		start = at
	}
	return append(out, c.markdown(text[start:])...)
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
