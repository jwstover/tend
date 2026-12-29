package tui

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/task"
)

// previewOn is the agents view over one chat session.
func previewOn(t *testing.T, items ...api.TranscriptItem) (tea.Model, *store.Store, task.Session) {
	t.Helper()
	stubCapturePaneStyled(t, func(task.Session) (string, error) {
		t.Error("a chat session has no pane to capture")
		return "", nil
	})
	ctx := context.Background()
	m, s := wideApp(t)
	tk, err := s.AddTask(ctx, "fix the bug")
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	if err := s.SetBody(ctx, tk.ID, "Reproduce with the fixture."); err != nil {
		t.Fatalf("SetBody: %v", err)
	}
	sess, err := s.CreateAgentSession(ctx, task.Session{
		TaskID: tk.ID, ExternalID: "ext", Cwd: "/tmp/work", Label: "a chat", Agent: "claude",
		Holder: "h", Status: task.SessionWorking,
	}, "s-1", nil)
	if err != nil {
		t.Fatalf("CreateAgentSession: %v", err)
	}
	testSessions.say(sess.ID, items...)
	m = drive(t, m, refreshMsg{})
	m = enterAgents(t, m)
	return m, s, sess
}

func said() []api.TranscriptItem {
	return []api.TranscriptItem{
		{ID: "h:1", Kind: api.TranscriptUserMessage, Text: "count to two"},
		{ID: "h:2", Kind: api.TranscriptAgentText, Text: "one two"},
	}
}

func TestAgentsViewShowsAChatsConversation(t *testing.T) {
	m, s, sess := previewOn(t, said()...)
	got := screen(m)
	for _, want := range []string{"CHAT", "› count to two", "one two"} {
		if !strings.Contains(got, want) {
			t.Errorf("preview missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Reproduce with the fixture.") {
		t.Errorf("the task is shown, not the conversation:\n%s", got)
	}

	// What arrives on the stream is shown.
	m = drive(t, m, chatItemsMsg{follow: m.(app).av.chat.follow, items: append(said(),
		api.TranscriptItem{ID: "h:3", Kind: api.TranscriptAgentText, Text: "and three", Unsaved: true})})
	if got := screen(m); !strings.Contains(got, "and three") {
		t.Errorf("new text is not shown:\n%s", got)
	}

	// So is a waiting approval, which is not answered from here.
	m = ask(t, m, s, sess.ID)
	got = screen(m)
	if !strings.Contains(got, "Approval needed: rm -rf build") || strings.Contains(got, "Yes, proceed") {
		t.Errorf("approval in the preview:\n%s", got)
	}
	drive(t, m, keyPress('1'))
	if calls := testSessions.made(); len(calls) != 0 {
		t.Errorf("calls = %q", calls)
	}

	// `v` flips to the task and back.
	m = drive(t, m, keyPress('v'))
	if got := screen(m); !strings.Contains(got, "Reproduce with the fixture.") || m.(app).av.chat.follow != nil {
		t.Errorf("after v, want the task and nothing followed:\n%s", got)
	}
	m = drive(t, m, keyPress('v'))
	if got := screen(m); !strings.Contains(got, "count to two") {
		t.Errorf("after v again, want the conversation:\n%s", got)
	}

	// Leaving the view stops following by the next tick.
	f := m.(app).av.chat.follow
	m = drive(t, m, keyPress('q'))
	m = drive(t, m, paneTickMsg{})
	if f.ctx.Err() == nil || m.(app).av.chat.follow != nil {
		t.Error("still following after leaving the view")
	}
}

// Only the end of a long saved conversation is read.
func TestAgentsViewPreviewReadsTheEnd(t *testing.T) {
	long := []api.TranscriptItem{
		{ID: "h:1", Kind: api.TranscriptAgentText, Text: strings.Repeat("old ", previewTail/2)},
		{ID: "h:2", Kind: api.TranscriptAgentText, Text: "the newest words"},
	}
	m, s, sess := previewOn(t, long...)
	var size int64
	for _, it := range long {
		b, err := json.Marshal(it)
		if err != nil {
			t.Fatal(err)
		}
		size += int64(len(b)) + 1
	}
	commitSize(t, s, sess.ID, size)
	testSessions.from = nil
	m = drive(t, m, keyPress('v'))
	m = drive(t, m, keyPress('v'))
	if want := []int64{size - previewTail}; !slices.Equal(testSessions.from, want) {
		t.Errorf("followed from %v, want %v", testSessions.from, want)
	}
	if got := screen(m); !strings.Contains(got, "the newest words") {
		t.Errorf("the end is not shown:\n%s", got)
	}
}

// An end with nothing to draw, a long command's output, is read again from
// the start.
func TestAgentsViewPreviewReadsAllWhenTheEndIsBlank(t *testing.T) {
	items := []api.TranscriptItem{{ID: "h:1", Kind: api.TranscriptToolCall, ToolCallID: "c", Text: "make noise"}}
	piece := strings.Repeat("x", 4<<10)
	for i := range previewTail/len(piece) + 2 {
		items = append(items, message("h:o"+strconv.Itoa(i),
			`{"sessionUpdate":"tool_call_update","toolCallId":"c","_meta":{"terminal_output_delta":{"data":"`+piece+`"}}}`))
	}
	m, s, sess := previewOn(t, items...)
	var size int64
	for _, it := range items {
		b, err := json.Marshal(it)
		if err != nil {
			t.Fatal(err)
		}
		size += int64(len(b)) + 1
	}
	commitSize(t, s, sess.ID, size)
	testSessions.from = nil
	m = drive(t, m, keyPress('v'))
	m = drive(t, m, keyPress('v'))
	if want := []int64{size - previewTail, 0}; !slices.Equal(testSessions.from, want) {
		t.Errorf("followed from %v, want %v", testSessions.from, want)
	}
	if got := screen(m); !strings.Contains(got, "make noise") {
		t.Errorf("the call is not shown:\n%s", got)
	}
}

func commitSize(t *testing.T, s *store.Store, id, size int64) {
	t.Helper()
	ok, err := s.CommitTranscript(context.Background(), task.HolderTranscript{Holder: "h", SessionID: id, Size: size})
	if err != nil || !ok {
		t.Fatalf("CommitTranscript: %v, %v", ok, err)
	}
}

// An ended session has its task and recap, as a tmux one does.
func TestAgentsViewEndedChatShowsTheTask(t *testing.T) {
	m, s, sess := previewOn(t, said()...)
	m = update(t, m, s, sess.ID, task.SessionUpdate{Status: task.SessionEnded})
	m = drive(t, m, keyPress('C'))
	if got := screen(m); strings.Contains(got, "count to two") || !strings.Contains(got, "Reproduce with") {
		t.Errorf("want the task:\n%s", got)
	}
	if m.(app).av.chat.follow != nil {
		t.Error("still following an ended session")
	}
}
