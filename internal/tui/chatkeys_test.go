package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/task"
)

var pageUp = tea.KeyPressMsg{Code: tea.KeyPgUp}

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
