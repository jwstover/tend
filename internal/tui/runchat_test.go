package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/workflow"
)

// A step the daemon runs shows in the run view as its conversation, the same
// blocks the chat view draws, and ⏎ opens that chat.
func TestRunViewShowsAStepsConversation(t *testing.T) {
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	sess, err := s.CreateAgentSession(context.Background(), task.Session{
		TaskID: l.tk.ID, ExternalID: "conv-1", Cwd: l.run.Cwd, Label: "implement", Agent: "claude",
		Holder: "h", Status: task.SessionWorking, StepRunID: &l.stepRun.ID,
	}, "s-step", nil)
	if err != nil {
		t.Fatalf("CreateAgentSession: %v", err)
	}
	testSessions.say(sess.ID, api.TranscriptItem{ID: "h:1", Kind: api.TranscriptAgentText, Text: "reading the scheduler"})
	m = drive(t, m, tea.WindowSizeMsg{Width: 160, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)
	if got := screen(m); !strings.Contains(got, "reading the scheduler") || !strings.Contains(got, "⏎") {
		t.Fatalf("the log pane should show the conversation and offer the chat:\n%s", got)
	}

	// A step asking for a permission is not shown as running.
	if err := s.SetSessionStatus(context.Background(), "conv-1", task.SessionBlocked); err != nil {
		t.Fatalf("SetSessionStatus: %v", err)
	}
	m = drive(t, m, refreshMsg{})
	if got := screen(m); !strings.Contains(got, "waiting for permission") {
		t.Fatalf("the run view should say the step is asking:\n%s", got)
	}

	m = drive(t, m, enter())
	if a := m.(app); a.mode != modeChat || a.chat.id != sess.ID || a.chat.takeover.set() {
		t.Fatalf("mode=%v chat=%d takeover=%v, want the step's chat, watching", a.mode, a.chat.id, a.chat.takeover)
	}
}
