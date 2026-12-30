package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/transcript"
)

// call is a tool call and, with a status that ends it, its result.
func call(id, title, data, output string) []api.TranscriptItem {
	out := []api.TranscriptItem{{ID: id, Kind: api.TranscriptToolCall, ToolCallID: "c" + id, Text: title, Data: json.RawMessage(data)}}
	var d struct{ Status string }
	_ = json.Unmarshal([]byte(data), &d)
	if d.Status == "completed" || d.Status == "failed" {
		out = append(out, api.TranscriptItem{ID: id + ":result", Kind: api.TranscriptToolResult, ToolCallID: "c" + id,
			Text: output, Data: json.RawMessage(`{"status":"` + d.Status + `"}`)})
	}
	return out
}

func numbered(prefix string, n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "%s%d\n", prefix, i)
	}
	return b.String()
}

func toConversation(t *testing.T, m tea.Model) tea.Model {
	t.Helper()
	return drive(t, m, escKey)
}

func TestChatFoldsToolOutput(t *testing.T) {
	items := call("h:1", "run tests", `{"status":"failed","kind":"execute"}`, numbered("out", 30))
	items = append(items, call("h:2", "read main.go", `{"status":"completed","kind":"read"}`, numbered("src", 4))...)
	m, _, _ := chatOn(t, items...)
	got := screen(m)
	for _, want := range []string{"run tests  ✗ failed", "out30", "out23", "22 more lines", "read main.go  ✓  4 lines"} {
		if !strings.Contains(got, want) {
			t.Errorf("folded: missing %q\n%s", want, got)
		}
	}
	for _, dont := range []string{"out22\n", "src1"} {
		if strings.Contains(got, dont) {
			t.Errorf("folded: shows %q\n%s", dont, got)
		}
	}
	m = toConversation(t, m)
	// With nothing selected, o takes the last call on screen.
	m = drive(t, m, keyPress('o'))
	if got := screen(m); !strings.Contains(got, "src1") {
		t.Errorf("o did not unfold the read:\n%s", got)
	}
	m = drive(t, m, keyPress('o'))
	m = drive(t, m, keyPress('K'))
	m = drive(t, m, keyPress('o'))
	if got := screen(m); !strings.Contains(got, "❯ run tests") || !strings.Contains(got, "out15") || strings.Contains(got, "more lines") {
		t.Errorf("o did not unfold the selected call:\n%s", got)
	}
	m = drive(t, m, keyPress('Z'))
	m = drive(t, m, keyPress('G'))
	if got := screen(m); !strings.Contains(got, "src1") || !strings.Contains(got, "out30") {
		t.Errorf("Z did not unfold all:\n%s", got)
	}
}

func TestChatShowsOutputAsItComes(t *testing.T) {
	m, _, _ := chatOn(t,
		api.TranscriptItem{ID: "h:1", Kind: api.TranscriptToolCall, ToolCallID: "c", Text: "make",
			Data: json.RawMessage(`{"status":"in_progress","kind":"execute"}`)},
		message("h:2", `{"sessionUpdate":"tool_call_update","toolCallId":"c","_meta":{"terminal_output_delta":{"data":"compiling\n"}}}`),
		message("h:3", `{"sessionUpdate":"tool_call_update","toolCallId":"c","_meta":{"terminal_output_delta":{"data":"link\u001b[31ming\n10%\r100%\n"}}}`),
	)
	got := screen(m)
	for _, want := range []string{"⚙ make  …", "│ compiling", "│ linking", "│ 100%"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q\n%s", want, got)
		}
	}
	if strings.Contains(got, "10%\r") || strings.Contains(got, "│ 10%") {
		t.Errorf("shows what was overwritten:\n%s", got)
	}
}

// The content of a call is whole where the pieces may not be, and the two
// are not joined.
func TestToolOutput(t *testing.T) {
	result := func(text, raw string) chatEntry {
		return chatEntry{result: &api.TranscriptItem{Text: text, Output: json.RawMessage(raw)}}
	}
	content := callData{Content: []toolContent{{Type: "content", Content: &struct {
		Text string `json:"text"`
	}{Text: "one\ntwo\n"}}}}
	for _, tc := range []struct {
		name string
		e    chatEntry
		d    callData
		want string
	}{
		{"content over pieces", result("two\n", ""), content, "one\ntwo"},
		{"pieces", result("a\nb\n", `[{"type":"terminal","terminalId":"x"}]`), callData{}, "a\nb"},
		{"a string", result("", `"done"`), callData{}, "done"},
		{"an MCP result", result("", `{"content":[{"type":"text","text":"ok"}]}`), callData{}, "ok"},
		{"pieces after the end", chatEntry{live: "a\nb", result: &api.TranscriptItem{Text: "a\n"}}, callData{}, "a\nb"},
	} {
		if got := toolOutput(tc.e, tc.d); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestChatShowsEditsAsDiffs(t *testing.T) {
	m, _, _ := chatOn(t, call("h:1", "Edit notes.txt",
		`{"status":"completed","kind":"edit","locations":[{"path":"/tmp/notes.txt","line":7}],`+
			`"content":[{"type":"diff","path":"/tmp/notes.txt","oldText":"alpha\nbeta\ngamma","newText":"alpha\nBETA\ngamma"}]}`,
		"")...)
	got := screen(m)
	for _, want := range []string{"M notes.txt  +1 −1", "8   - beta", "8 + BETA", "7 7   alpha"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q\n%s", want, got)
		}
	}
}

func TestEditDiff(t *testing.T) {
	old := numbered("l", 40)
	f := editDiff("f", &old, strings.Replace(strings.Replace(old, "l3\n", "", 1), "l30\n", "l30\nnew\n", 1), 1)
	if f.Added != 1 || f.Removed != 1 || len(f.Hunks) != 2 {
		t.Fatalf("added %d, removed %d, hunks %d", f.Added, f.Removed, len(f.Hunks))
	}
	h := f.Hunks[1]
	if h.OldStart != 28 || h.NewStart != 27 || h.OldLines != 6 || h.NewLines != 7 {
		t.Errorf("hunk = %+v", h)
	}
	// A piece of a file is not numbered; a new file is, from 1.
	piece := "a"
	if l := editDiff("f", &piece, "b", 0).Hunks[0].Lines[0]; l.OldNo != 0 {
		t.Errorf("a piece was numbered: %+v", l)
	}
	if l := editDiff("f", nil, "x\ny\n", 0).Hunks[0].Lines[1]; l.NewNo != 2 {
		t.Errorf("a new file's second line = %+v", l)
	}
}

func TestChatScrollsAndStaysPut(t *testing.T) {
	var items []api.TranscriptItem
	for i := range 100 {
		items = append(items, api.TranscriptItem{ID: fmt.Sprintf("h:%d", i), Kind: api.TranscriptUserMessage, Text: fmt.Sprintf("message %d;", i)})
	}
	m, _, sess := chatOn(t, items...)
	m = toConversation(t, m)
	m = drive(t, m, keyPress('g'))
	if got := screen(m); !strings.Contains(got, "message 0;") || !strings.Contains(got, "more below") {
		t.Fatalf("g did not reach the top:\n%s", got)
	}
	m = drive(t, m, keyPress('j'))
	m = drive(t, m, keyPress('j'))
	top := screen(m)
	// More arriving does not move a view that was scrolled.
	a := m.(app)
	more := append(a.chat.items, api.TranscriptItem{ID: "h:new", Kind: api.TranscriptAgentText, Text: "newest"})
	m = drive(t, m, chatItemsMsg{follow: a.chat.follow, items: more})
	if got := screen(m); got != top {
		t.Errorf("the view moved:\n%s\nwas:\n%s", got, top)
	}
	m = drive(t, m, keyPress('G'))
	if got := screen(m); !strings.Contains(got, "newest") || strings.Contains(got, "more below") {
		t.Errorf("G did not reach the end:\n%s", got)
	}
	m = drive(t, m, keyPress('k'))
	if got := screen(m); !strings.Contains(got, "more below") {
		t.Errorf("k did not leave the end:\n%s", got)
	}
	m = drive(t, m, keyPress('j'))
	if !m.(app).chat.bottom {
		t.Errorf("j at the end did not follow again (session %d)", sess.ID)
	}
}

// long is a conversation of n items, as heavy as a real one: replies in
// markdown, commands with output, and edits.
func long(n int) []api.TranscriptItem {
	reply := "## What I found\n\nThe handler **drops** the error:\n\n```go\nif err != nil {\n\treturn nil\n}\n```\n\n- first point\n- second point with `code`\n"
	var out []api.TranscriptItem
	for i := 0; len(out) < n; i++ {
		id := func(s string) string { return fmt.Sprintf("h:%d%s", i, s) }
		out = append(out, api.TranscriptItem{ID: id("u"), Kind: api.TranscriptUserMessage, Text: "please look at the next one"})
		out = append(out, api.TranscriptItem{ID: id("a"), Kind: api.TranscriptAgentText, Text: reply})
		out = append(out, call(id("x"), "go test ./...", `{"status":"completed","kind":"execute"}`, numbered("ok  some/package ", 200))...)
		out = append(out, call(id("e"), "Edit main.go", `{"status":"completed","kind":"edit","content":[{"type":"diff","path":"main.go","oldText":`+
			quote(numbered("x := ", 60))+`,"newText":`+quote(strings.Replace(numbered("x := ", 60), "x := 30\n", "x := thirty\n", 1))+`}]}`, "")...)
		out = append(out, message(id("o"), `{"sessionUpdate":"session_info_update"}`))
	}
	return out[:n]
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// Opening a long conversation and working in it costs what is on screen
// (tend task #334: under 300ms to open, under 50ms a key press).
func TestChatIsQuickWithALongConversation(t *testing.T) {
	items := long(1000)
	raw, err := transcript.Encode(items...)
	if err != nil {
		t.Fatal(err)
	}
	m, _, _ := chatOn(t)
	a := m.(app)
	a.width, a.height = 160, 50
	a.resize()

	start := time.Now()
	conv := transcript.NewConversation()
	_, _ = conv.Write(raw)
	var model tea.Model = a
	model, _ = model.Update(chatItemsMsg{follow: a.chat.follow, items: conv.Items()})
	view := model.View().Content
	opened := time.Since(start)
	if !strings.Contains(view, "main.go") {
		t.Fatalf("not the end of the conversation:\n%s", screen(model))
	}

	var slowest time.Duration
	press := func(msg tea.Msg) {
		start := time.Now()
		model, _ = model.Update(msg)
		_ = model.View()
		slowest = max(slowest, time.Since(start))
	}
	press(keyPress('h')) // into the prompt box
	press(escKey)
	for _, k := range []rune{'k', 'k', 'K', 'o', 'o', 'G', 'g', 'j', 'G', 'i', 'a'} {
		press(keyPress(k))
	}
	press(pageUp)
	press(pageUp)
	// A reply streaming in redraws with each piece.
	all := conv.Items()
	for i := range 5 {
		all = append(all[:1000], api.TranscriptItem{ID: "h:live", Kind: api.TranscriptAgentText,
			Text: strings.Repeat("a line of the reply with `code` as it comes\n\n", 800+i), Unsaved: true})
		if i == 0 {
			// Its pieces are rendered once; the first piece of news pays.
			model, _ = model.Update(chatItemsMsg{follow: a.chat.follow, items: all})
			_ = model.View()
		}
		press(chatItemsMsg{follow: a.chat.follow, items: all})
	}
	t.Logf("opened in %v, slowest key press or piece %v, %d blocks rendered", opened, slowest, model.(app).chat.cache.renders)
	// The race detector makes everything several times slower.
	limit := time.Duration(1)
	if raceEnabled {
		limit = 10
	}
	if opened > limit*300*time.Millisecond {
		t.Errorf("opened in %v", opened)
	}
	if slowest > limit*50*time.Millisecond {
		t.Errorf("slowest redraw %v", slowest)
	}
	if n := model.(app).chat.cache.renders; n > 200 {
		t.Errorf("%d blocks rendered of %d items", n, len(items))
	}
}
