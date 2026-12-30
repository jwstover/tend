package tui

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/vcs"
	"github.com/jwstover/tend/internal/wire"
)

var (
	enterKey = tea.KeyPressMsg{Code: tea.KeyEnter}
	escKey   = tea.KeyPressMsg{Code: tea.KeyEscape}
	ctrlC    = tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
)

func typeInto(t *testing.T, m tea.Model, text string) tea.Model {
	t.Helper()
	for _, r := range text {
		m = drive(t, m, keyPress(r))
	}
	return m
}

func screen(m tea.Model) string { return ansi.Strip(m.View().Content) }

// chatOn is an app with the chat view open on a new session of one task.
func chatOn(t *testing.T, items ...api.TranscriptItem) (tea.Model, *store.Store, task.Session) {
	t.Helper()
	ctx := context.Background()
	m, s := newTestApp(t)
	tk, err := s.AddTask(ctx, "fix the bug")
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	sess, err := s.CreateAgentSession(ctx, task.Session{
		TaskID: tk.ID, ExternalID: "ext", Cwd: "/tmp", Label: "a chat", Agent: "codex",
		Model: "gpt", Mode: "read-only", Holder: "h", Status: task.SessionIdle,
	}, "s-1", nil)
	if err != nil {
		t.Fatalf("CreateAgentSession: %v", err)
	}
	testSessions.say(sess.ID, items...)
	m = drive(t, m, openChatMsg{sess})
	return m, s, sess
}

// update applies what the daemon would have saved, and tells the app.
func update(t *testing.T, m tea.Model, s *store.Store, id int64, u task.SessionUpdate) tea.Model {
	t.Helper()
	u.Offset = 1
	if err := s.ApplySessionUpdate(context.Background(), id, "h", u); err != nil {
		t.Fatalf("ApplySessionUpdate: %v", err)
	}
	return drive(t, m, dbChangedMsg{})
}

func ask(t *testing.T, m tea.Model, s *store.Store, id int64) tea.Model {
	t.Helper()
	return update(t, m, s, id, task.SessionUpdate{
		Status: task.SessionBlocked,
		Permission: &task.SessionPermission{
			RPCID: "0", Title: "rm -rf build", Detail: `{"command":"rm -rf build"}`,
			Options: []task.PermissionOption{{ID: "yes", Label: "Yes, proceed"}, {ID: "no", Label: "No, stop"}},
		},
	})
}

func TestChatShowsTheConversation(t *testing.T) {
	m, _, _ := chatOn(t,
		api.TranscriptItem{ID: "h:1", Kind: api.TranscriptUserMessage, Text: "count to two"},
		api.TranscriptItem{ID: "h:2", Kind: api.TranscriptThinking, Text: "easy"},
		api.TranscriptItem{ID: "h:3", Kind: api.TranscriptToolCall, ToolCallID: "c", Text: "seq 2\x1b[31m", Data: json.RawMessage(`{"status":"pending"}`)},
		api.TranscriptItem{ID: "h:other", Kind: api.TranscriptOther, Data: json.RawMessage(`{"method":"initialize"}`)},
		api.TranscriptItem{ID: "h:3:result", Kind: api.TranscriptToolResult, ToolCallID: "c", Data: json.RawMessage(`{"status":"completed"}`)},
		api.TranscriptItem{ID: "h:4", Kind: api.TranscriptAgentText, Text: "**one**"},
		api.TranscriptItem{ID: "h:4", Kind: api.TranscriptAgentText, Text: "**one** two", Unsaved: false},
	)
	got := screen(m)
	for _, want := range []string{"› count to two", "✻ easy", "⚙ seq 2  ✓", "one two", "Codex · gpt · mode read-only", "mode read-only"} {
		if !strings.Contains(got, want) {
			t.Errorf("chat missing %q:\n%s", want, got)
		}
	}
	for _, dont := range []string{"initialize", "**"} {
		if strings.Contains(got, dont) {
			t.Errorf("chat shows %q:\n%s", dont, got)
		}
	}
}

func TestChatSendsAPromptAndKeepsARefusedOne(t *testing.T) {
	m, _, sess := chatOn(t)
	testSessions.err = &wire.Error{Message: task.ErrPromptBusy.Error(), Data: &api.ErrorData{Kind: api.ErrBusy}}
	m = typeInto(t, m, "do it")
	m = drive(t, m, tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl}) // a second line
	m = typeInto(t, m, "now")
	m = drive(t, m, enterKey)
	a := m.(app)
	if a.chat.input.Value() != "do it\nnow" {
		t.Fatalf("draft after a refusal = %q, want it kept", a.chat.input.Value())
	}
	if !strings.Contains(screen(m), "still working") {
		t.Errorf("no reason shown:\n%s", screen(m))
	}

	// Any other refusal is shown as the daemon put it.
	testSessions.err = &wire.Error{Message: "run 7 is running this step: pause the run first",
		Data: &api.ErrorData{Kind: api.ErrBusy}}
	m = drive(t, m, enterKey)
	if !strings.Contains(screen(m), "pause the run first") {
		t.Errorf("the daemon's reason is not shown:\n%s", screen(m))
	}

	testSessions.err = nil
	m = drive(t, m, enterKey)
	if got := m.(app).chat.input.Value(); got != "" {
		t.Errorf("draft after sending = %q, want empty", got)
	}
	want := "prompt " + idText(sess.ID) + " do it\nnow"
	if !slices.Contains(testSessions.made(), want) {
		t.Errorf("calls = %q, want %q", testSessions.made(), want)
	}
}

func TestChatPaste(t *testing.T) {
	m, _, _ := chatOn(t)
	m = drive(t, m, escKey)
	m = drive(t, m, tea.PasteMsg{Content: "one\ntwo"})
	if a := m.(app); !a.chat.composing || a.chat.input.Value() != "one\ntwo" {
		t.Errorf("composing %v, draft %q", a.chat.composing, a.chat.input.Value())
	}
}

func TestChatApproval(t *testing.T) {
	m, s, sess := chatOn(t)
	m = ask(t, m, s, sess.ID)
	got := screen(m)
	for _, want := range []string{"Approval needed: rm -rf build", "$ rm -rf build", "1  Yes, proceed", "2  No, stop", "waiting for you"} {
		if !strings.Contains(got, want) {
			t.Errorf("approval missing %q:\n%s", want, got)
		}
	}
	// With nothing typed, one key answers from the prompt box.
	m = drive(t, m, keyPress('2'))
	if !slices.Contains(testSessions.made(), "answer no") {
		t.Fatalf("calls = %q, want answer no", testSessions.made())
	}
	a := m.(app)
	if len(a.chat.perms) != 0 || !a.chat.composing {
		t.Errorf("after answering: %d open, composing %v; want none and still in the box", len(a.chat.perms), a.chat.composing)
	}
	if strings.Contains(screen(m), "Approval needed") {
		t.Errorf("answered request still shown:\n%s", screen(m))
	}
}

// Typing never approves anything.
func TestChatDigitWhileTypingDoesNotAnswer(t *testing.T) {
	m, s, sess := chatOn(t)
	m = typeInto(t, m, "step ")
	m = ask(t, m, s, sess.ID)
	m = typeInto(t, m, "1")
	if calls := testSessions.made(); len(calls) != 0 {
		t.Fatalf("calls = %q, want none", calls)
	}
	if got := m.(app).chat.input.Value(); got != "step 1" {
		t.Fatalf("draft = %q", got)
	}
	m = drive(t, m, escKey)
	drive(t, m, keyPress('1'))
	if !slices.Contains(testSessions.made(), "answer yes") {
		t.Errorf("calls = %q, want answer yes", testSessions.made())
	}
}

// A request that arrives as a prompt is being started leaves the keyboard
// where it was.
func TestChatApprovalLeavesTypingAlone(t *testing.T) {
	m, s, sess := chatOn(t)
	m = ask(t, m, s, sess.ID)
	m = typeInto(t, m, "haqX")
	a := m.(app)
	if a.mode != modeChat || a.chat.input.Value() != "haqX" {
		t.Errorf("mode %v, draft %q; want the chat with haqX typed", a.mode, a.chat.input.Value())
	}
	if calls := testSessions.made(); len(calls) != 0 {
		t.Errorf("calls = %q, want none", calls)
	}
}

// An answer from another client clears the request.
func TestChatApprovalAnsweredElsewhere(t *testing.T) {
	ctx := context.Background()
	m, s, sess := chatOn(t)
	m = ask(t, m, s, sess.ID)
	open, err := s.OpenPermissions(ctx, sess.ID)
	if err != nil || len(open) != 1 {
		t.Fatalf("OpenPermissions = %v, %v", open, err)
	}
	if _, err := s.AnswerPermission(ctx, open[0].ID, "yes", ""); err != nil {
		t.Fatal(err)
	}
	m = drive(t, m, dbChangedMsg{})
	if strings.Contains(screen(m), "Approval needed") {
		t.Errorf("still shown:\n%s", screen(m))
	}
}

// The task list shows a session waiting on the user.
func TestChatWaitingShowsOnTheTaskList(t *testing.T) {
	m, s, sess := chatOn(t)
	m = ask(t, m, s, sess.ID)
	m = drive(t, m, escKey)
	m = drive(t, m, keyPress('q'))
	a := m.(app)
	if a.mode != modeList {
		t.Fatalf("mode = %v, want the list", a.mode)
	}
	if got := a.sessionStatus[sess.TaskID]; got != task.SessionBlocked {
		t.Errorf("list status = %q, want blocked", got)
	}
}

func TestChatInterruptAndEnd(t *testing.T) {
	m, s, sess := chatOn(t)
	m = update(t, m, s, sess.ID, task.SessionUpdate{Status: task.SessionWorking})
	m = drive(t, m, ctrlC)
	if !slices.Contains(testSessions.made(), "interrupt") {
		t.Fatalf("calls = %q, want interrupt", testSessions.made())
	}
	m = drive(t, m, escKey)
	m = drive(t, m, keyPress('X'))
	if m.(app).confirm == nil {
		t.Fatal("ending a session does not ask")
	}
	drive(t, m, keyPress('y'))
	if !slices.Contains(testSessions.made(), "stop") {
		t.Errorf("calls = %q, want stop", testSessions.made())
	}
}

// A prompt to an ended session resumes it first.
func TestChatPromptResumesAnEndedSession(t *testing.T) {
	m, s, sess := chatOn(t)
	m = update(t, m, s, sess.ID, task.SessionUpdate{Status: task.SessionEnded})
	m = typeInto(t, m, "again")
	drive(t, m, enterKey)
	calls := testSessions.made()
	if len(calls) != 2 || calls[0] != "resume" || !strings.HasPrefix(calls[1], "prompt ") {
		t.Errorf("calls = %q, want resume then prompt", calls)
	}
}

// A message for a view since left changes nothing.
func TestChatDropsStaleMessages(t *testing.T) {
	m, _, _ := chatOn(t)
	old := m.(app).chat
	m = drive(t, m, escKey)
	m = drive(t, m, keyPress('q'))
	m = drive(t, m, chatItemsMsg{follow: old.follow, items: []api.TranscriptItem{{ID: "x", Kind: api.TranscriptAgentText, Text: "late"}}})
	m = drive(t, m, chatSessionMsg{gen: old.gen, err: errors.New("late")})
	a := m.(app)
	if a.mode != modeList || len(a.chat.items) != 0 || a.status.isErr {
		t.Errorf("mode %v, %d items, status %q", a.mode, len(a.chat.items), a.status.text)
	}
}

// A resumed session is followed again, from where its stream ended.
func TestChatFollowsAResumedSession(t *testing.T) {
	ctx := context.Background()
	m, s, sess := chatOn(t, api.TranscriptItem{ID: "h:1", Kind: api.TranscriptAgentText, Text: "before"})
	m = update(t, m, s, sess.ID, task.SessionUpdate{Status: task.SessionEnded})
	testSessions.say(sess.ID, api.TranscriptItem{ID: "i:1", Kind: api.TranscriptAgentText, Text: "after"})
	if _, err := s.ReleaseSession(ctx, sess.ID, "h", task.SessionEnded, ""); err != nil {
		t.Fatal(err)
	}
	m = drive(t, m, dbChangedMsg{})
	if strings.Contains(screen(m), "after") {
		t.Fatal("followed an ended session")
	}
	if ok, err := s.HoldSession(ctx, sess.ID, "i", task.SessionIdle); err != nil || !ok {
		t.Fatalf("HoldSession = %v, %v", ok, err)
	}
	m = drive(t, m, dbChangedMsg{})
	if got := screen(m); !strings.Contains(got, "before") || !strings.Contains(got, "after") {
		t.Errorf("want both halves:\n%s", got)
	}
}

func startChatByKeys(t *testing.T) (tea.Model, *store.Store) {
	t.Helper()
	ctx := context.Background()
	m, s := newTestApp(t)
	if _, err := s.AddTask(ctx, "do the thing"); err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress('r'))
	m = drive(t, m, enterKey) // + new chat session
	if !m.(app).cs.agentPicker.open {
		t.Fatalf("no agent picker:\n%s", screen(m))
	}
	return m, s
}

func TestChatStart(t *testing.T) {
	m, _ := startChatByKeys(t)
	m = drive(t, m, keyPress('2')) // Codex
	a := m.(app)
	if a.promptKind != promptChatCwd || a.prompt.Value() != a.startCwd {
		t.Fatalf("prompt %v %q, want the cwd of a chat", a.promptKind, a.prompt.Value())
	}
	m = drive(t, m, enterKey)
	a = m.(app)
	if a.mode != modeChat || a.chat.id == 0 || a.chat.sess.Agent != "codex" {
		t.Fatalf("mode %v, chat %d %q", a.mode, a.chat.id, a.chat.sess.Agent)
	}
	if want := "start codex " + a.startCwd; !slices.Contains(testSessions.made(), want) {
		t.Errorf("calls = %q, want %q", testSessions.made(), want)
	}
}

// The adapter is installed on first use, after asking.
func TestChatStartInstallsTheAdapter(t *testing.T) {
	m, _ := startChatByKeys(t)
	testAgents.install = "@x/claude-acp 1.0"
	m = drive(t, m, keyPress('1'))
	a := m.(app)
	if a.confirm == nil || !strings.Contains(screen(m), "@x/claude-acp 1.0") {
		t.Fatalf("not asked:\n%s", screen(m))
	}
	if len(testAgents.installed) != 0 {
		t.Fatal("installed before being told to")
	}
	m = drive(t, m, keyPress('y'))
	if !slices.Equal(testAgents.installed, []string{"claude"}) {
		t.Fatalf("installed %v", testAgents.installed)
	}
	if m.(app).promptKind != promptChatCwd {
		t.Errorf("no cwd prompt after installing:\n%s", screen(m))
	}
}

func TestChatStartFailureIsShown(t *testing.T) {
	m, _ := startChatByKeys(t)
	m = drive(t, m, keyPress('1'))
	testSessions.err = errors.New("claude is not signed in")
	m = drive(t, m, enterKey)
	if got := screen(m); !strings.Contains(got, "did not start: claude is not signed in") {
		t.Errorf("no reason shown:\n%s", got)
	}
}

func idText(id int64) string { return strconv.FormatInt(id, 10) }

// $EDITOR's text goes into the prompt box, unsent.
func TestChatEditor(t *testing.T) {
	m, _, _ := chatOn(t)
	path := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(path, []byte("from the editor\n\nsecond paragraph\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m = drive(t, m, chatEditorMsg{gen: m.(app).chat.gen, path: path})
	a := m.(app)
	if got := a.chat.input.Value(); got != "from the editor\n\nsecond paragraph" {
		t.Errorf("draft = %q", got)
	}
	if len(testSessions.made()) != 0 {
		t.Errorf("calls = %q, want none", testSessions.made())
	}
}

// An edit's request shows the file and its text, which only the
// conversation carries for some agents.
func TestPermissionDetailOfAnEdit(t *testing.T) {
	items := []api.TranscriptItem{
		{ID: "h:1", Kind: api.TranscriptToolCall, ToolCallID: "e", Data: json.RawMessage(
			`{"content":[{"type":"diff","path":"/w/a.txt","oldText":"old\n","newText":"new\n"}]}`)},
		{ID: "h:2", Kind: api.TranscriptOther, Data: json.RawMessage(
			`{"id":1,"method":"session/request_permission","params":{"toolCall":{"toolCallId":"e","locations":[{"path":"/w/a.txt"}]}}}`)},
		// The same id from an earlier agent process.
		{ID: "g:9", Kind: api.TranscriptOther, Data: json.RawMessage(
			`{"id":1,"method":"session/request_permission","params":{"toolCall":{"toolCallId":"z","rawInput":{"command":"nope"}}}}`)},
	}
	got := detailOf(items)
	want := []string{"/w/a.txt", "- old", "+ new"}
	if !slices.Equal(got, want) {
		t.Errorf("detail = %q, want %q", got, want)
	}
}

// message is an other item holding a session update as the agent sent it.
func message(id, update string) api.TranscriptItem {
	return api.TranscriptItem{ID: id, Kind: api.TranscriptOther,
		Data: json.RawMessage(`{"method":"session/update","params":{"update":` + update + `}}`)}
}

func spawned(id, task, kind, name string) api.TranscriptItem {
	return message(id, `{"sessionUpdate":"async_task_spawned","asyncTaskId":"`+task+
		`","taskType":"`+kind+`","name":"`+name+`","toolCallId":"c-`+task+`"}`)
}

func TestChatStopsWhatIsRunning(t *testing.T) {
	m, _, _ := chatOn(t,
		spawned("h:1", "a", "shell", "sleep 60"),
		spawned("h:2", "b", "shell", "done already"),
		message("h:3", `{"sessionUpdate":"async_task_state_update","asyncTaskId":"b","state":"completed"}`),
		spawned("old:4", "c", "shell", "from an earlier agent"),
	)
	got := screen(m)
	if !strings.Contains(got, "running  sleep 60") || !strings.Contains(got, "ctrl+c stops") {
		t.Errorf("what is running is not shown:\n%s", got)
	}
	for _, dont := range []string{"done already", "earlier agent"} {
		if strings.Contains(got, dont) {
			t.Errorf("shown as running: %q\n%s", dont, got)
		}
	}
	m = typeInto(t, m, "draft")
	m = drive(t, m, ctrlC)
	if got := testSessions.made(); !slices.Equal(got, []string{"stop background"}) {
		t.Errorf("calls = %q", got)
	}
	if a := m.(app); a.chat.input.Value() != "draft" || a.mode != modeChat {
		t.Errorf("draft %q, mode %v", a.chat.input.Value(), a.mode)
	}
}

// An agent working of its own accord has no prompt for an interrupt to
// reach.
func TestChatStopsAnUnpromptedTurn(t *testing.T) {
	m, s, sess := chatOn(t, spawned("h:1", "a", "turn", "Claude is working"))
	m = update(t, m, s, sess.ID, task.SessionUpdate{Status: task.SessionWorking})
	drive(t, m, ctrlC)
	got := testSessions.made()
	slices.Sort(got)
	if !slices.Equal(got, []string{"interrupt", "stop background"}) {
		t.Errorf("calls = %q", got)
	}
}

func TestChatExit(t *testing.T) {
	for _, status := range []task.SessionStatus{task.SessionIdle, task.SessionWorking, task.SessionEnded} {
		t.Run(string(status), func(t *testing.T) {
			m, s, sess := chatOn(t)
			if status == task.SessionWorking {
				m = ask(t, m, s, sess.ID) // with a request open too
			}
			m = update(t, m, s, sess.ID, task.SessionUpdate{Status: status})
			m = typeInto(t, m, "/exit")
			m = drive(t, m, enterKey)
			if m.(app).mode == modeChat {
				t.Error("still in the chat")
			}
			var want []string
			if status != task.SessionEnded {
				want = []string{"stop"}
			}
			if got := testSessions.made(); !slices.Equal(got, want) {
				t.Errorf("calls = %q, want %q", got, want)
			}
		})
	}
}

// detailOf is what a request with RPC id 1 shows, its diffs as marked lines.
func detailOf(items []api.TranscriptItem) []string {
	out, diffs := newChatCache(80, true).permissionDetail(task.SessionPermission{Holder: "h", RPCID: "1"}, items)
	for _, f := range diffs {
		out = append(out, f.Path())
		for _, h := range f.Hunks {
			for _, l := range h.Lines {
				out = append(out, map[vcs.LineKind]string{vcs.LineAdd: "+ ", vcs.LineDel: "- ", vcs.LineContext: "  "}[l.Kind]+l.Text)
			}
		}
	}
	return out
}

// offers is what an agent says it has: commands, and a model and mode list.
func offers() []api.TranscriptItem {
	return []api.TranscriptItem{
		{ID: "h:0", Kind: api.TranscriptOther, Data: json.RawMessage(`{"id":"new","result":{"configOptions":[` +
			`{"id":"model","options":[{"value":"gpt","name":"The Model"},{"value":"mini","name":"The Small One"}]},` +
			`{"id":"mode","options":[{"value":"read-only","name":"Read-only"},{"value":"agent","name":"Auto review"}]}]}}`)},
		message("h:1", `{"sessionUpdate":"available_commands_update","availableCommands":[`+
			`{"name":"compact","description":"make room"},{"name":"review","description":"look it over"},{"name":"$draw","description":"a picture"}]}`),
	}
}

func TestChatCompletesTheAgentsCommands(t *testing.T) {
	m, _, sess := chatOn(t, offers()...)
	m = typeInto(t, m, "/")
	got := screen(m)
	for _, want := range []string{"/compact  make room", "/review", "/exit"} {
		if !strings.Contains(got, want) {
			t.Errorf("list missing %q\n%s", want, got)
		}
	}
	if strings.Contains(got, "$draw") {
		t.Errorf("another mark's commands are listed:\n%s", got)
	}
	m = typeInto(t, m, "rev")
	m = drive(t, m, enterKey)
	if got := m.(app).chat.input.Value(); got != "/review " {
		t.Fatalf("draft = %q", got)
	}
	m = typeInto(t, m, "this")
	m = drive(t, m, enterKey)
	if want := "prompt " + idText(sess.ID) + " /review this"; !slices.Contains(testSessions.made(), want) {
		t.Errorf("calls = %q", testSessions.made())
	}

	// A command typed out is sent at once; a name with its own mark keeps it.
	m = typeInto(t, m, "/compact")
	m = drive(t, m, enterKey)
	if want := "prompt " + idText(sess.ID) + " /compact"; !slices.Contains(testSessions.made(), want) {
		t.Errorf("calls = %q", testSessions.made())
	}
	m = typeInto(t, m, "$dr")
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.(app).chat.input.Value(); got != "$draw " {
		t.Errorf("draft = %q", got)
	}
	// esc closes the list and leaves the draft.
	m = drive(t, m, ctrlC) // clears the draft
	m = typeInto(t, m, "/co")
	m = drive(t, m, escKey)
	if a := m.(app); !a.chat.composing || a.chat.input.Value() != "/co" || len(a.completions()) != 0 {
		t.Errorf("composing %v, draft %q", a.chat.composing, a.chat.input.Value())
	}
}

func TestChatChangesModeAndModel(t *testing.T) {
	m, _, _ := chatOn(t, offers()...)
	// Once in the header and once under the conversation.
	if got := screen(m); strings.Count(got, "mode Read-only") != 2 {
		t.Errorf("the mode is not shown by name in both places:\n%s", got)
	}
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if got := screen(m); !strings.Contains(got, "Auto review") {
		t.Fatalf("no mode picker:\n%s", got)
	}
	m = drive(t, m, keyPress('2'))
	m = drive(t, m, escKey)
	m = drive(t, m, keyPress('M'))
	drive(t, m, keyPress('2'))
	want := []string{"set model= mode=agent", "set model=mini mode="}
	if got := testSessions.made(); !slices.Equal(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
}

func TestChatAsksBeforeTurningApprovalsOff(t *testing.T) {
	for mode, title := range map[string]string{
		"bypassPermissions":        "turn approvals off? No asking",
		"agent-full-access":        "turn approvals off? No asking",
		"permission-profile:loose": "switch to your profile No asking?",
	} {
		t.Run(mode, func(t *testing.T) {
			m, _, _ := chatOn(t, api.TranscriptItem{ID: "h:0", Kind: api.TranscriptOther, Data: []byte(
				`{"id":"new","result":{"configOptions":[{"id":"mode","options":[{"value":"read-only","name":"Read-only"},` +
					`{"value":` + strconv.Quote(mode) + `,"name":"No asking"},{"value":"agent","name":"Auto review"}]}]}}`)})
			pick := func(m tea.Model, n rune) tea.Model {
				m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
				return drive(t, m, keyPress(n))
			}
			m = pick(m, '2')
			if got := screen(m); !strings.Contains(got, title) {
				t.Fatalf("no confirmation:\n%s", got)
			}
			m = drive(t, m, escKey)
			if calls := testSessions.made(); len(calls) != 0 || m.(app).confirm != nil || !m.(app).chat.composing {
				t.Fatalf("after esc: calls %q", calls)
			}
			m = drive(t, pick(m, '2'), keyPress('y'))
			m = pick(m, '3')
			want := []string{"set model= mode=" + mode, "set model= mode=agent"}
			if got := testSessions.made(); !slices.Equal(got, want) || m.(app).confirm != nil {
				t.Errorf("calls = %q, want %q", got, want)
			}
		})
	}
}
