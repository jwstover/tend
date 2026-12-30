package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/task"
)

var (
	pageUp = tea.KeyPressMsg{Code: tea.KeyPgUp}
	ctrlD  = tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl}
)

// exitWindow sets how long a first ctrl+d stays armed during a test.
func exitWindow(t *testing.T, d time.Duration) {
	t.Helper()
	old := chatExitWindow
	chatExitWindow = d
	t.Cleanup(func() { chatExitWindow = old })
}

// stillInChat fails unless the chat is open and its session left alone.
func stillInChat(t *testing.T, m tea.Model) {
	t.Helper()
	if m.(app).mode != modeChat {
		t.Error("left the chat")
	}
	if got := testSessions.made(); len(got) != 0 {
		t.Errorf("calls = %q, want none", got)
	}
}

func TestChatEscGoesBackToThePromptBox(t *testing.T) {
	m, _, _ := chatOn(t)
	for _, leave := range []rune{'q', 'h'} {
		m = drive(t, m, escKey)
		if a := m.(app); a.mode != modeChat || a.chat.composing {
			t.Fatalf("esc in the box: mode %v, composing %v", a.mode, a.chat.composing)
		}
		m = drive(t, m, escKey)
		if a := m.(app); a.mode != modeChat || !a.chat.composing {
			t.Fatalf("esc in the conversation: mode %v, composing %v", a.mode, a.chat.composing)
		}
		out := drive(t, drive(t, m, escKey), keyPress(leave))
		if out.(app).mode == modeChat {
			t.Errorf("%c did not leave", leave)
		}
		m = drive(t, out, openChatMsg{m.(app).chat.sess})
	}
}

func TestChatCtrlHLeavesTheSessionRunning(t *testing.T) {
	ctrlH := tea.KeyPressMsg{Code: 'h', Mod: tea.ModCtrl}
	for name, blur := range map[string]bool{"box": false, "conversation": true} {
		t.Run(name, func(t *testing.T) {
			m, s, sess := chatOn(t)
			m = update(t, m, s, sess.ID, task.SessionUpdate{Status: task.SessionWorking})
			m = typeInto(t, m, "half a thought")
			if blur {
				m = drive(t, m, escKey)
			}
			m = drive(t, m, ctrlH)
			if m.(app).mode == modeChat {
				t.Fatal("still in the chat")
			}
			if got := testSessions.made(); len(got) != 0 {
				t.Errorf("calls = %q, want the session left alone", got)
			}
			m = drive(t, m, openChatMsg{sess})
			if got := m.(app).chat.input.Value(); got != "half a thought" {
				t.Errorf("draft on return = %q, want it kept", got)
			}
		})
	}
}

func TestChatExitIsNotKeptAsADraft(t *testing.T) {
	m, _, sess := chatOn(t)
	m = drive(t, typeInto(t, m, "/exit"), enterKey)
	m = drive(t, m, openChatMsg{sess})
	if got := m.(app).chat.input.Value(); got != "" {
		t.Errorf("draft = %q, want none", got)
	}
}

func TestChatCtrlDTwiceEndsTheSession(t *testing.T) {
	for _, tc := range []struct {
		status task.SessionStatus
		hint   string
		calls  []string
	}{
		{task.SessionIdle, "again quickly to end the session", []string{"stop"}},
		{task.SessionWorking, "again quickly to end the session", []string{"stop"}},
		{task.SessionEnded, "again quickly to leave", nil},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			exitWindow(t, time.Minute)
			m, s, sess := chatOn(t)
			if tc.status == task.SessionWorking {
				m = ask(t, m, s, sess.ID) // with a request open too
			}
			m = update(t, m, s, sess.ID, task.SessionUpdate{Status: tc.status})
			m = drive(t, m, ctrlD)
			stillInChat(t, m)
			if got := screen(m); !strings.Contains(got, tc.hint) {
				t.Errorf("no %q after one press:\n%s", tc.hint, got)
			}
			m = drive(t, m, ctrlD)
			if m.(app).mode == modeChat {
				t.Error("still in the chat")
			}
			if got := testSessions.made(); !slices.Equal(got, tc.calls) {
				t.Errorf("calls = %q, want %q", got, tc.calls)
			}
		})
	}
}

func TestChatCtrlDIsDisarmedByAnotherKey(t *testing.T) {
	exitWindow(t, time.Minute)
	m, _, _ := chatOn(t)
	m = typeInto(t, drive(t, m, ctrlD), "x")
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	stillInChat(t, drive(t, m, ctrlD))
}

func TestChatCtrlDTwiceSlowly(t *testing.T) {
	exitWindow(t, 0)
	m, _, _ := chatOn(t)
	stillInChat(t, drive(t, drive(t, m, ctrlD), ctrlD))
}

func TestChatCtrlDDeletesForwardInADraft(t *testing.T) {
	exitWindow(t, time.Minute)
	m, _, _ := chatOn(t)
	m = drive(t, typeInto(t, m, "ab"), tea.KeyPressMsg{Code: tea.KeyHome})
	m = drive(t, m, ctrlD)
	stillInChat(t, m)
	if got := m.(app).chat.input.Value(); got != "b" {
		t.Errorf("draft = %q, want %q", got, "b")
	}
}

func TestChatCtrlDScrollsTheConversation(t *testing.T) {
	exitWindow(t, time.Minute)
	m, _, _ := chatOn(t)
	m = drive(t, m, escKey)
	stillInChat(t, drive(t, drive(t, m, ctrlD), ctrlD))
}
