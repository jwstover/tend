package tui

// The chat view (tend task #334): a session the daemon runs over ACP, shown
// as a conversation. The transcript comes from the daemon as a stream
// (chatfollow.go); the session and its open permission requests are read
// from the database, as everything else in the TUI is, so a change made by
// the daemon or by another TUI arrives with dbChangedMsg.
//
// The keyboard is either in the prompt box or on the conversation. Keys
// that answer a permission request work only on the conversation, so that
// typing never approves anything.

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/vcs"
	"github.com/jwstover/tend/internal/wire"
)

const (
	// chatMaxInput is how tall the prompt box grows before it scrolls.
	chatMaxInput = 8
	// chatDetailLines caps what is shown of one permission request.
	chatDetailLines = 200
	// chatRunningLines caps the list of what is still running.
	chatRunningLines = 3
)

// chatArmDelay is how long a permission request must have been on screen
// before a digit answers it, so a key already on its way does not. A var
// for the tests.
var chatArmDelay = 600 * time.Millisecond

// chatExitWindow is how soon a second ctrl+d must follow the first to end
// the session. A var for the tests.
var chatExitWindow = time.Second

type chatState struct {
	// takeover is set when the session is a paused step's: leaving asks
	// what its run does next (takeover.go).
	takeover takeoverRef

	// gen tells this opening of the view from earlier ones: a message for
	// another is stale.
	gen int
	// id is the session, 0 while it is being started.
	id     int64
	taskID int64
	agent  string // while starting; then the session's

	sess    task.Session
	loaded  bool
	perms   []task.SessionPermission
	armedAt map[int64]time.Time // by permission id, when digits start to work
	// exitUntil is until when a second ctrl+d ends the session.
	exitUntil time.Time

	items   []api.TranscriptItem
	follow  *chatFollow
	cache   *chatCache
	running []runningTask // what the agent has left running
	// What the agent offers; menuSel is the command highlighted, and
	// dismissed the draft whose list was closed.
	commands  []agentCommand
	options   map[string][]configValue
	menuSel   int
	dismissed string
	entries   []chatEntry    // the conversation's blocks, permission requests last
	index     map[string]int // entry id to its place
	bottom    bool           // stay at the end as the conversation grows
	anchor    string         // else the entry at the top, and the line of it
	line      int
	// selected is the tool call that o unfolds; toggled are those unfolded,
	// or folded again while allOpen.
	selected string
	toggled  map[string]bool
	allOpen  bool

	input     textarea.Model
	composing bool
	sending   bool
	problem   string // why the view has nothing to show, or lost the stream

	returnMode viewMode
}

type (
	chatSessionMsg struct {
		gen   int
		sess  task.Session
		perms []task.SessionPermission
		err   error
	}
	chatSentMsg struct {
		gen  int
		text string
		err  error
	}
	// chatActionMsg is how an interrupt, a stop or an answer went.
	chatActionMsg struct {
		gen  int
		note string
		err  error
	}
	chatEditorMsg struct {
		gen  int
		path string
		err  error
	}
)

// chatInputStyles are the modal's, without the blink: a blink is a redraw of
// the whole view.
func chatInputStyles(isDark bool) textarea.Styles {
	st := modalInputStyles(isDark)
	st.Cursor.Blink = false
	return st
}

func newChatInput(isDark bool) textarea.Model {
	ta := textarea.New()
	ta.ShowLineNumbers = false
	ta.Prompt = "▌ "
	ta.Placeholder = "prompt the agent"
	ta.DynamicHeight = true
	ta.MinHeight = 1
	ta.MaxHeight = chatMaxInput
	ta.MaxContentHeight = 10000 // how much a prompt holds; MaxHeight only what shows
	ta.SetStyles(chatInputStyles(isDark))
	ta.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "alt+enter", "ctrl+j"))
	return ta
}

// enterChat switches to the chat view. sessionID is 0 for a session still
// being started.
func (a *app) enterChat(sessionID, taskID int64, agent string) tea.Cmd {
	back := a.mode
	if a.mode == modeChat {
		back = a.chat.returnMode
	}
	a.chat.follow.stop()
	a.chat = chatState{
		gen: a.chat.gen + 1, id: sessionID, taskID: taskID, agent: agent,
		armedAt: map[int64]time.Time{}, input: newChatInput(a.isDark), bottom: true, returnMode: back,
		toggled: map[string]bool{},
	}
	a.chat.input.SetValue(a.chatDrafts[sessionID])
	a.mode = modeChat
	a.status = flash{}
	a.resize()
	// A new session is for typing into; an old one is for reading first.
	var cmd tea.Cmd
	if sessionID == 0 {
		cmd = a.chatCompose()
		return cmd
	}
	return tea.Batch(a.chatCompose(), a.loadChatSession(), a.startChatFollow())
}

// leaveChat goes back to where the chat was opened from. The session goes on
// without the view, and what was typed but not sent is there on return.
func (a *app) leaveChat() tea.Cmd {
	a.keepChatDraft()
	ref, busy := a.chat.takeover, a.chat.takeover.set() && a.chatBusy()
	a.chat.follow.stop()
	a.chat = chatState{gen: a.chat.gen + 1, returnMode: a.chat.returnMode}
	a.mode = a.chat.returnMode
	a.resize()
	cmds := []tea.Cmd{a.reloadCmd(), a.syncDetail(true)}
	if ref.set() {
		cmds = append(cmds, a.takeoverLeft(ref, busy))
	}
	return tea.Batch(cmds...)
}

func (a *app) keepChatDraft() {
	c := &a.chat
	if c.id == 0 {
		return
	}
	draft := c.input.Value()
	// One being sent is the agent's already.
	if c.sending || strings.TrimSpace(draft) == "" {
		delete(a.chatDrafts, c.id)
		return
	}
	if a.chatDrafts == nil {
		a.chatDrafts = map[int64]string{}
	}
	a.chatDrafts[c.id] = draft
}

func (a *app) chatCompose() tea.Cmd {
	a.chat.composing = true
	return a.chat.input.Focus()
}

func (a *app) chatBlur() {
	a.chat.composing = false
	a.chat.input.Blur()
}

func (a app) loadChatSession() tea.Cmd {
	gen, id := a.chat.gen, a.chat.id
	if id == 0 {
		return nil
	}
	return func() tea.Msg {
		msg := chatSessionMsg{gen: gen}
		if msg.sess, msg.err = a.store.GetSession(a.ctx, id); msg.err != nil {
			return msg
		}
		msg.perms, msg.err = a.store.OpenPermissions(a.ctx, id)
		return msg
	}
}

// applyChatSession takes a fresh read of the session and what it waits on.
func (a *app) applyChatSession(msg chatSessionMsg) tea.Cmd {
	c := &a.chat
	if msg.gen != c.gen {
		return nil
	}
	if msg.err != nil {
		if errors.Is(msg.err, task.ErrSessionNotFound) {
			c.problem = "this session is gone: its task was deleted"
			c.follow.stop()
		} else {
			a.status = flash{text: msg.err.Error(), isErr: true}
		}
		return nil
	}
	c.sess, c.loaded, c.perms = msg.sess, true, msg.perms
	c.taskID, c.agent = msg.sess.TaskID, msg.sess.Agent

	var cmds []tea.Cmd
	// A new request is scrolled into view. It leaves the keyboard where it
	// was: whoever is typing must not find their keys run as commands.
	for _, p := range c.perms {
		if _, seen := c.armedAt[p.ID]; !seen {
			c.armedAt[p.ID] = time.Now().Add(chatArmDelay)
			c.bottom = true
		}
	}
	// The stream ended with the session; a resumed one has more.
	if c.follow.outlived(c.sess.Holder) {
		cmds = append(cmds, a.restartChatFollow())
	}
	a.chatRender()
	return tea.Batch(cmds...)
}

// chatRender lists the conversation's blocks again. Rendering waits until
// one is looked at.
func (a *app) chatRender() {
	c := &a.chat
	if c.cache == nil {
		return
	}
	c.cache.cwd = c.sess.Cwd
	var stopped map[string]bool
	c.running, stopped = c.cache.running(c.items, c.sess.Holder)
	c.commands, c.options = c.cache.offered(c.items)
	entries := c.cache.entries(c.items, stopped, c.running)
	for _, p := range c.perms {
		entries = append(entries, chatEntry{id: "perm:" + strconv.FormatInt(p.ID, 10), gap: len(entries) > 0, perm: &p})
	}
	c.entries, c.index = entries, make(map[string]int, len(entries))
	for i, e := range entries {
		c.index[e.id] = i
	}
}

// --- layout -----------------------------------------------------------------

func (a *app) chatResize() {
	width := max(a.width-4, 20)
	a.chat.input.SetWidth(max(a.width-2, 20))
	if a.chat.cache == nil || a.chat.cache.width != width || a.chat.cache.dark != a.isDark {
		a.chat.cache = newChatCache(width, a.isDark)
		a.chatRender()
	}
}

// chatPage is how many lines of the conversation show: the body less what
// is between it and the status line, that line, and the prompt box.
func (a app) chatPage() int {
	return max(a.bodyHeight-1-len(a.runningLines())-len(a.menuLines())-a.chat.input.Height(), 1)
}

// runningLines lists what the agent has left running.
func (a app) runningLines() []string {
	s, running := a.styles, a.chat.running
	var out []string
	for i, t := range running {
		if i == chatRunningLines {
			out = append(out, "  "+s.Muted.Render(fmt.Sprintf("%s %d more running", s.Glyphs.Ellipsis, len(running)-i)))
			break
		}
		name := oneLine(t.name)
		if name == "" {
			name = "a background task"
		}
		out = append(out, "  "+s.Accent.Render("▸ running  ")+
			s.Dimmed.Render(truncTail(name, max(a.width-34, 10), s.Glyphs.Ellipsis))+
			s.Muted.Render("  ctrl+c stops"))
	}
	return out
}

// --- keys -------------------------------------------------------------------

func (a app) handleChatKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Any key between two ctrl+d makes the second a first one again.
	exitUntil := a.chat.exitUntil
	a.chat.exitUntil = time.Time{}
	// The list of commands has the keys that move and pick in it.
	if a.chat.composing && a.completionKey(msg.String()) {
		return a, nil
	}
	switch msg.String() {
	case "shift+tab":
		if a.chat.composing {
			a.openChatChoice(optionMode)
			return a, nil
		}
	case "ctrl+o":
		a.openChatChoice(optionModel)
		return a, nil
	case "ctrl+c":
		switch {
		case a.chatBusy() && a.chatWorkingUnprompted():
			// There may be no prompt to interrupt: stop what it is doing.
			return a, tea.Batch(a.chatInterrupt(), a.chatStopRunning())
		case a.chatBusy():
			return a, a.chatInterrupt()
		case len(a.chat.running) > 0:
			return a, a.chatStopRunning()
		case a.chat.input.Value() != "":
			a.chat.input.Reset()
			return a, nil
		}
		return a, a.leaveChat()
	case "ctrl+h":
		// As in a tmux session: back to tend, the agent left running.
		return a, a.leaveChat()
	case "pgup":
		a.chatScroll(-a.chatPage())
		return a, nil
	case "pgdown":
		a.chatScroll(a.chatPage())
		return a, nil
	case "ctrl+g":
		return a, a.chatEditor()
	}
	if a.chat.composing {
		switch msg.String() {
		case "esc":
			a.chatBlur()
			return a, nil
		case "enter":
			return a, a.chatSend()
		case "ctrl+d":
			// With a draft it is the box's own delete-forward.
			if a.chat.input.Value() == "" {
				return a, a.chatCtrlD(exitUntil)
			}
		}
		// With nothing typed, a digit answers a waiting request.
		if n, ok := chatOption(msg); ok && a.chat.input.Value() == "" &&
			len(a.chat.perms) > 0 && n < len(a.chat.perms[0].Options) {
			return a, a.chatAnswer(n)
		}
		var cmd tea.Cmd
		draft := a.chat.input.Value()
		a.chat.input, cmd = a.chat.input.Update(msg)
		if a.chat.input.Value() != draft {
			a.chat.menuSel = 0
		}
		return a, cmd
	}
	switch msg.String() {
	case "m":
		a.openChatChoice(optionMode)
	case "M":
		a.openChatChoice(optionModel)
	case "i", "enter", "esc":
		return a, a.chatCompose()
	case "q", "h":
		return a, a.leaveChat()
	case "j", "down":
		a.chatScroll(1)
	case "k", "up":
		a.chatScroll(-1)
	case "ctrl+d":
		a.chatScroll(a.chatPage() / 2)
	case "ctrl+u":
		a.chatScroll(-a.chatPage() / 2)
	case "g":
		a.moveTo(chatPos{})
	case "tab", "J":
		a.selectTool(1)
	case "shift+tab", "K":
		a.selectTool(-1)
	case "o", "l", "space":
		a.toggleOutput()
	case "Z":
		a.foldAll()
	case "G":
		a.chat.bottom = true
	case "X":
		a.armSessionStop()
	case "?":
		a.status = flash{text: "i/esc type · J/K select · o unfold · Z all · m mode · M model · 1-9 answer · ctrl+c stop · /exit, X or ctrl+d twice in the box end · q/ctrl+h back"}
	default:
		if n, ok := chatOption(msg); ok {
			return a, a.chatAnswer(n)
		}
	}
	return a, nil
}

// chatOption is the option a digit key stands for, counting from zero.
func chatOption(msg tea.KeyPressMsg) (int, bool) {
	if len(msg.Text) != 1 || msg.Text[0] < '1' || msg.Text[0] > '9' {
		return 0, false
	}
	return int(msg.Text[0] - '1'), true
}

// chatPaste puts pasted text in the prompt box, wherever the keyboard was.
func (a app) chatPaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	focus := tea.Cmd(nil)
	if !a.chat.composing {
		focus = a.chatCompose()
	}
	var cmd tea.Cmd
	a.chat.input, cmd = a.chat.input.Update(msg)
	return a, tea.Batch(focus, cmd)
}

// chatBusy reports whether there is a turn to interrupt.
func (a app) chatBusy() bool {
	switch a.chat.sess.Status {
	case task.SessionWorking, task.SessionBlocked:
		return a.chat.sess.Holder != ""
	}
	// A prompt on its way to a session closed while idle.
	return a.chat.sending && a.chat.id != 0
}

func (a app) chatWorkingUnprompted() bool {
	return slices.ContainsFunc(a.chat.running, func(t runningTask) bool { return t.turn })
}

// --- actions ----------------------------------------------------------------

func (a *app) chatSend() tea.Cmd {
	c := &a.chat
	text := c.input.Value()
	switch {
	case strings.TrimSpace(text) == "":
		return nil
	case strings.TrimSpace(text) == chatExit:
		return a.chatExitSession()
	case c.id == 0:
		a.status = flash{text: "the agent is still starting — send this when it is ready", isErr: true}
		return nil
	case c.sending:
		a.status = flash{text: "still sending the last one", isErr: true}
		return nil
	}
	c.sending, c.bottom = true, true
	gen, id, ended := c.gen, c.id, c.sess.Status == task.SessionEnded
	sessions, ctx := a.sessions, a.ctx
	return func() tea.Msg {
		if ended {
			if err := sessions.Resume(ctx, id); err != nil {
				return chatSentMsg{gen: gen, text: text, err: err}
			}
		}
		return chatSentMsg{gen: gen, text: text, err: sessions.Prompt(ctx, id, text)}
	}
}

func (a *app) applyChatSent(msg chatSentMsg) tea.Cmd {
	if msg.gen != a.chat.gen {
		if msg.err != nil {
			a.status = flash{text: "the prompt was not sent: " + chatErrorText(msg.err), isErr: true}
		}
		return nil
	}
	a.chat.sending = false
	switch {
	case msg.err != nil:
		// The draft stays in the box.
		a.status = flash{text: chatErrorText(msg.err), isErr: true}
	case a.chat.input.Value() == msg.text:
		a.chat.input.Reset()
	}
	return a.loadChatSession()
}

// chatErrorText says a refusal in the view's own terms where it can.
func chatErrorText(err error) string {
	var refused *wire.Error
	if errors.As(err, &refused) && refused.Kind() == api.ErrBusy &&
		strings.Contains(refused.Message, task.ErrPromptBusy.Error()) {
		return "the agent is still working — ctrl+c interrupts, or send this when it is done"
	}
	return err.Error()
}

func (a app) chatInterrupt() tea.Cmd {
	gen, id, sessions, ctx := a.chat.gen, a.chat.id, a.sessions, a.ctx
	return func() tea.Msg {
		return chatActionMsg{gen: gen, note: "interrupted", err: sessions.Interrupt(ctx, id)}
	}
}

func (a app) chatStopRunning() tea.Cmd {
	gen, id, sessions, ctx := a.chat.gen, a.chat.id, a.sessions, a.ctx
	return func() tea.Msg {
		return chatActionMsg{gen: gen, note: "stopping what is running", err: sessions.StopBackground(ctx, id)}
	}
}

// chatExit is tend's own command, never sent to the agent.
const chatExit = "/exit"

// chatCtrlD ends the session on the second of two quick presses, as ctrl+d
// does in a terminal session. until is when the first one lapses.
func (a *app) chatCtrlD(until time.Time) tea.Cmd {
	now := time.Now()
	if now.Before(until) {
		return a.chatExitSession()
	}
	a.chat.exitUntil = now.Add(chatExitWindow)
	text := "press ctrl+d again quickly to end the session"
	if a.chat.sess.Status == task.SessionEnded {
		text = "press ctrl+d again quickly to leave"
	}
	a.status = flash{text: text}
	return nil
}

// chatExitSession ends the session and leaves the view, without asking:
// /exit was typed out in full, or ctrl+d pressed twice.
func (a *app) chatExitSession() tea.Cmd {
	c := &a.chat
	if c.id == 0 {
		a.status = flash{text: "the agent is still starting — ctrl+h leaves; X ends it once it is ready", isErr: true}
		return nil
	}
	gen, id, ended := c.gen, c.id, c.sess.Status == task.SessionEnded
	sessions, ctx := a.sessions, a.ctx
	c.input.Reset() // not a draft to come back to
	leave := a.leaveChat()
	if ended {
		return leave
	}
	return tea.Batch(leave, func() tea.Msg {
		return chatActionMsg{gen: gen, note: "ending the session", err: sessions.Stop(ctx, id)}
	})
}

// armSessionStop asks before ending the session in view.
func (a *app) armSessionStop() {
	if a.chat.id == 0 {
		return
	}
	if a.chat.sess.Status == task.SessionEnded {
		a.status = flash{text: "session already ended"}
		return
	}
	gen, id := a.chat.gen, a.chat.id
	a.confirm = &confirmation{
		title: "end this session? " + oneLine(a.chat.sess.Label),
		desc:  "end it, with a recap on the task",
		run: func(a app) tea.Cmd {
			return func() tea.Msg {
				return chatActionMsg{gen: gen, note: "ending the session", err: a.sessions.Stop(a.ctx, id)}
			}
		},
	}
	a.resize()
}

// chatAnswer chooses option n of the oldest open request.
func (a *app) chatAnswer(n int) tea.Cmd {
	c := &a.chat
	if len(c.perms) == 0 {
		return nil
	}
	p := c.perms[0]
	if n >= len(p.Options) || time.Now().Before(c.armedAt[p.ID]) {
		return nil
	}
	option := p.Options[n]
	gen, sessions, ctx := c.gen, a.sessions, a.ctx
	return func() tea.Msg {
		return chatActionMsg{gen: gen, note: "answered: " + option.Label, err: sessions.Answer(ctx, p.ID, option.ID)}
	}
}

func (a *app) applyChatAction(msg chatActionMsg) tea.Cmd {
	var refused *wire.Error
	switch {
	case errors.As(msg.err, &refused) && refused.Kind() == api.ErrAlreadyAnswered:
		// Another client got there first; the message names what it chose.
		a.status = flash{text: refused.Message}
	case msg.err != nil:
		a.status = flash{text: msg.err.Error(), isErr: true}
	default:
		a.status = flash{kind: flashEdit, text: msg.note}
	}
	if msg.gen != a.chat.gen {
		return nil
	}
	return a.loadChatSession()
}

func (a app) chatEditor() tea.Cmd {
	gen := a.chat.gen
	return editInEditorCmd("tend-prompt-*.md", a.chat.input.Value(), func(path string, err error) tea.Msg {
		return chatEditorMsg{gen: gen, path: path, err: err}
	})
}

// applyChatEditor takes what $EDITOR left into the prompt box; sending it
// is still up to the user.
func (a *app) applyChatEditor(msg chatEditorMsg) tea.Cmd {
	defer os.Remove(msg.path)
	if msg.gen != a.chat.gen {
		return nil
	}
	if msg.err != nil {
		a.status = flash{text: "editor: " + msg.err.Error(), isErr: true}
		return nil
	}
	text, err := os.ReadFile(msg.path)
	if err != nil {
		a.status = flash{text: err.Error(), isErr: true}
		return nil
	}
	a.chat.input.SetValue(strings.TrimRight(string(text), "\n"))
	return a.chatCompose()
}

// --- view -------------------------------------------------------------------

func (a app) chatView() string {
	c := a.chat
	page := a.chatPage()
	window, _, _ := a.chatWindow()
	lines := make([]string, 0, a.bodyHeight)
	for _, l := range window {
		lines = append(lines, "  "+l)
	}
	if len(c.entries) == 0 {
		note := "no conversation yet"
		switch {
		case c.problem != "":
			note = c.problem
		case c.id == 0:
			note = "starting " + agentTitle(c.agent) + " — this can take a while"
		}
		for _, l := range wrapText(note, max(a.width-4, 20)) {
			lines = append(lines, "  "+a.styles.Muted.Render(l))
		}
	}
	for len(lines) < page {
		lines = append(lines, "")
	}
	lines = append(append(append(lines[:page], a.runningLines()...), a.menuLines()...), a.chatStatusLine())
	lines = append(lines, strings.Split(c.input.View(), "\n")...)
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, max(a.width, 1), "")
	}
	return strings.Join(lines, "\n")
}

// chatStatusLine is who is answering, in what mode, and what they are
// doing, above the prompt box.
func (a app) chatStatusLine() string {
	s, c := a.styles, a.chat
	sep := s.HeaderSep.Render(" · ")
	parts := []string{s.Title.Render(agentTitle(c.agent))}
	if c.loaded {
		if c.sess.Model != "" {
			parts = append(parts, s.Dimmed.Render(a.valueName(optionModel, c.sess.Model)))
		}
		parts = append(parts, s.Dimmed.Render("mode ")+s.Accent.Bold(true).Render(a.valueName(optionMode, c.sess.Mode)))
		parts = append(parts, a.chatStateCell())
	} else {
		parts = append(parts, s.Muted.Render("starting"+s.Glyphs.Ellipsis))
	}
	if c.sending {
		parts = append(parts, s.Muted.Render("sending"+s.Glyphs.Ellipsis))
	}
	if !c.bottom {
		parts = append(parts, s.Muted.Render("↓ more below (G)"))
	}
	line := "  " + strings.Join(parts, sep)
	switch {
	case len(c.perms) > 0 && c.composing && c.input.Value() != "":
		line += sep + chatAlert(s).Render("approval needed: esc, then a number")
	case len(c.perms) > 0:
		line += sep + chatAlert(s).Render("approval needed: press its number")
	case c.sess.Error != "":
		line += sep + chatAlert(s).Render(oneLine(c.sess.Error))
	case c.problem != "" && len(c.entries) > 0:
		line += sep + chatAlert(s).Render(oneLine(c.problem))
	}
	return line
}

func (a app) chatStateCell() string {
	s, sess := a.styles, a.chat.sess
	mark, style := sessionStatusCell(s, sess.Status)
	text := string(sess.Status)
	switch {
	case sess.Ending && sess.Status != task.SessionEnded:
		text = "ending"
	case sess.Status == task.SessionBlocked:
		text = "waiting for you"
	case sess.Status == task.SessionEnded:
		text = "ended — a prompt resumes it"
	}
	return style.Render(mark + " " + text)
}

// permissionLines is one open request as the conversation shows it: what
// the agent wants to do, then the options it sent, numbered.
func (a app) permissionLines(p task.SessionPermission) []string {
	s := a.styles
	width := max(a.width-6, 20)
	red := chatAlert(s)
	bar := red.Render("┃ ")
	lines := []string{bar + red.Bold(true).Render("Approval needed: ") +
		s.Title.Render(truncTail(oneLine(p.Title), max(width-20, 10), s.Glyphs.Ellipsis))}
	var detail []string
	var diffs []vcs.File
	if a.chat.cache != nil {
		detail, diffs = a.chat.cache.permissionDetail(p, a.chat.items)
	}
	if len(detail) > chatDetailLines {
		detail = append(detail[:chatDetailLines],
			fmt.Sprintf("%s %d more lines", s.Glyphs.Ellipsis, len(detail)-chatDetailLines))
	}
	for _, d := range detail {
		for _, l := range wrapText(d, width) {
			lines = append(lines, bar+s.Dimmed.Render(l))
		}
	}
	for _, l := range editLines(s, diffs, width, chatDetailLines) {
		lines = append(lines, bar+l)
	}
	lines = append(lines, bar)
	current := len(a.chat.perms) > 0 && a.chat.perms[0].ID == p.ID
	for i, o := range p.Options {
		number := "   "
		if current && i < 9 {
			number = fmt.Sprintf("%d  ", i+1)
		}
		for j, l := range wrapText(o.Label, width-3) {
			if j > 0 {
				number = "   "
			}
			lines = append(lines, bar+s.FooterKey.Render(number)+s.Title.Render(l))
		}
	}
	return lines
}

func (a app) chatHints() [][2]string {
	var hints [][2]string
	if a.chat.composing {
		hints = [][2]string{{"⏎", "send"}, {"alt+⏎", "newline"}, {"shift+tab", "mode"}, {"ctrl+o", "model"}, {"ctrl+g", "editor"}, {"esc", "conversation"}, {"ctrl+h", "back"}}
		if len(a.completions()) > 0 {
			return [][2]string{{"↑/↓", "choose"}, {"tab", "complete"}, {"⏎", "complete or send"}, {"esc", "close"}}
		}
		if len(a.chat.perms) > 0 && a.chat.input.Value() == "" {
			hints = append([][2]string{{"1-9", "answer"}}, hints...)
		}
	} else {
		if len(a.chat.perms) > 0 {
			hints = [][2]string{{"1-9", "answer"}}
		}
		hints = append(hints, [][2]string{{"i/esc", "type"}, {"j/k", "scroll"}, {"J/K", "select"}, {"o", "unfold"}, {"m", "mode"}, {"M", "model"}, {"X", "end"}, {"q", "back"}}...)
	}
	switch {
	case a.chatBusy():
		hints = append([][2]string{{"ctrl+c", "interrupt"}}, hints...)
	case len(a.chat.running) > 0:
		hints = append([][2]string{{"ctrl+c", "stop command"}}, hints...)
	case a.chat.composing:
		hints = append(hints, [2]string{"pgup/pgdn", "scroll"})
	}
	if a.chat.composing && a.chat.input.Value() == "" {
		hints = append(hints, [2]string{"ctrl+d twice", "end"})
	}
	return hints
}

// chatAlert is the error colour without the padding the footer's error
// style has.
func chatAlert(s Styles) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(s.Error.GetForeground())
}

func agentTitle(name string) string {
	for _, a := range machineAgents.Agents() {
		if a.name == name {
			return a.title
		}
	}
	return name
}
