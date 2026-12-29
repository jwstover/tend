package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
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
