package tui

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/workflow"
)

// tookOver is the step the chat view on screen is taking over, if any.
func tookOver(m tea.Model) takeoverRef {
	if a := m.(app); a.mode == modeChat {
		return a.chat.takeover
	}
	return takeoverRef{}
}

// leaveStepChat leaves the chat view from its prompt box.
func leaveStepChat(t *testing.T, m tea.Model) tea.Model {
	t.Helper()
	m = drive(t, m, esc())
	return drive(t, m, keyPress('q'))
}

// takeoverBack opens the step's conversation as a takeover and leaves it,
// for tests that start from an already-paused run.
func takeoverBack(t *testing.T, m tea.Model, l liveRun, sessRowID int64) tea.Model {
	t.Helper()
	a := m.(app)
	if err := a.store.SetSessionStatus(context.Background(), l.stepRun.SessionExternalID, task.SessionIdle); err != nil {
		t.Fatalf("SetSessionStatus: %v", err)
	}
	sess, err := a.store.GetSession(context.Background(), sessRowID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	m = drive(t, m, takeoverChatMsg{sess: sess, ref: takeoverRef{runID: l.run.ID, stepRunID: l.stepRun.ID}})
	return leaveStepChat(t, m)
}

// stepSessionRow finds the step's session row.
func stepSessionRow(t *testing.T, l liveRun, m tea.Model) task.Session {
	t.Helper()
	sessions, err := m.(app).store.ListSessionsForTask(context.Background(), l.tk.ID)
	if err != nil {
		t.Fatalf("ListSessionsForTask: %v", err)
	}
	for _, sess := range sessions {
		if sess.ExternalID == l.stepRun.SessionExternalID {
			return sess
		}
	}
	t.Fatalf("no session row for %s", l.stepRun.SessionExternalID)
	return task.Session{}
}

// The acceptance path: `t` on a running step pauses the run, waits for it
// to let go, opens the step's conversation as a takeover, and on leaving it
// offers the picker; "continue the run" asks for the outcome and a
// deliverable, records them on the step run and starts a fresh runner.
func TestTakeoverPausesRunThenFinishesStepByHand(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	if err := s.SetSessionStatus(ctx, l.stepRun.SessionExternalID, task.SessionIdle); err != nil {
		t.Fatalf("SetSessionStatus: %v", err)
	}
	row := stepSessionRow(t, l, m).ID
	m = drive(t, m, keyPress('t'))
	if run, _ := s.GetRun(ctx, l.run.ID); run.State != workflow.RunPaused {
		t.Fatalf("run state = %s after t, want paused", run.State)
	}
	if got := tookOver(m); got != (takeoverRef{runID: l.run.ID, stepRunID: l.stepRun.ID}) || m.(app).chat.id != row {
		t.Fatalf("chat = %+v on session %d, want the step's session marked with its run and step run", got, m.(app).chat.id)
	}
	// A step `claude -p` ran is taken on by the daemon first.
	if !slices.Contains(testSessions.calls, "resume") {
		t.Errorf("session calls = %v, want the old step's session resumed", testSessions.calls)
	}
	// Its conversation is where the typing goes.
	m = typeText(t, m, "also add a test")
	m = drive(t, m, enter())
	if !slices.Contains(testSessions.calls, "prompt "+strconv.FormatInt(row, 10)+" also add a test") {
		t.Errorf("session calls = %v, want the typed prompt sent", testSessions.calls)
	}
	m = leaveStepChat(t, m)
	a := m.(app)
	if !a.takeover.open || a.takeover.stage != takeoverChoose || a.takeover.stepRun.ID != l.stepRun.ID {
		t.Fatalf("takeover picker = %+v, want it open on the step's choices", a.takeover)
	}
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"back from implement", "is paused", "1 continue the run", "2 hand the step back",
		"3 rerun the step", "4 abandon the run", "esc leave the run paused"} {
		if !strings.Contains(content, want) {
			t.Errorf("takeover picker missing %q:\n%s", want, content)
		}
	}

	// continue → the outcome stage lists the step's edge outcomes.
	m = drive(t, m, enter())
	a = m.(app)
	if !a.takeover.open || a.takeover.stage != takeoverOutcome {
		t.Fatalf("picker = %+v, want the outcome stage", a.takeover)
	}
	content = ansi.Strip(m.View().Content)
	for _, want := range []string{"outcome for implement", "1 done", "esc back"} {
		if !strings.Contains(content, want) {
			t.Errorf("outcome stage missing %q:\n%s", want, content)
		}
	}
	// esc backs out to the choices, not out of the picker.
	m = drive(t, m, esc())
	if a := m.(app); !a.takeover.open || a.takeover.stage != takeoverChoose {
		t.Fatalf("picker = %+v after esc, want back on the choices", a.takeover)
	}
	m = drive(t, m, keyPress('1'))
	m = drive(t, m, keyPress('1'))
	a = m.(app)
	if a.takeover.open || !a.modal.Active() || a.modal.kind != modalTakeoverDeliverable || a.modal.extra != "done" || a.modal.target != l.stepRun.ID {
		t.Fatalf("picker=%v modal=%+v, want the deliverable modal for done on the step run", a.takeover.open, a.modal)
	}
	if !strings.Contains(a.modal.title, "implement → done") {
		t.Errorf("modal title = %q, want it to name the step and outcome", a.modal.title)
	}
	m = typeText(t, m, "PR #9")
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl})
	if m.(app).modal.Active() {
		t.Fatal("modal still active after submit")
	}
	waitFor(t, "step finished by hand", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.Finished() && sr.Outcome == "done" && sr.Deliverable == "PR #9"
	})
	if !testDaemon.sentOn(l.run.ID) {
		t.Errorf("daemon calls = %+v, want run %d sent on", testDaemon.calls, l.run.ID)
	}
	if a := m.(app); a.status.isErr || !strings.Contains(a.status.text, "resumed") {
		t.Errorf("status = %+v, want a resumed flash", a.status)
	}
}

// A step with no edges ends the run on any outcome, so continuing skips
// the outcome stage and goes straight to the deliverable as done.
func TestTakeoverContinueWithoutEdgesSkipsOutcomeStage(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunPaused)
	edges, err := s.ListEdges(ctx, l.wf.ID)
	if err != nil {
		t.Fatalf("ListEdges: %v", err)
	}
	for _, e := range edges {
		if e.FromStepID == l.agent.ID {
			if err := s.DeleteEdge(ctx, e.ID); err != nil {
				t.Fatalf("DeleteEdge: %v", err)
			}
		}
	}
	m = drive(t, m, refreshMsg{})
	m = takeoverBack(t, m, l, stepSessionRow(t, l, m).ID)
	if !m.(app).takeover.open {
		t.Fatal("picker did not open")
	}
	m = drive(t, m, keyPress('1'))
	a := m.(app)
	if a.takeover.open || !a.modal.Active() || a.modal.extra != workflow.OutcomeDone {
		t.Fatalf("picker=%v modal=%+v, want the deliverable modal for done with no outcome stage", a.takeover.open, a.modal)
	}
}

// A step that called finish_step from inside the taken-over session has
// nothing left to decide: the picker offers continue and abandon only, and
// continue just starts a runner.
func TestTakeoverFinishedStepOffersContinueOnly(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunPaused)
	if err := s.FinishStepRun(ctx, l.stepRun.ID, "done", "PR #8"); err != nil {
		t.Fatalf("FinishStepRun: %v", err)
	}
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = takeoverBack(t, m, l, stepSessionRow(t, l, m).ID)

	a := m.(app)
	if !a.takeover.open || len(a.takeover.items) != 2 {
		t.Fatalf("picker = %+v with %d choices, want continue and abandon only", a.takeover, len(a.takeover.items))
	}
	content := ansi.Strip(m.View().Content)
	if !strings.Contains(content, "handed off as done") || strings.Contains(content, "rerun the step") {
		t.Errorf("picker should say the step handed off and not offer a rerun:\n%s", content)
	}
	m = drive(t, m, keyPress('1'))
	if !testDaemon.sentOn(l.run.ID) {
		t.Errorf("daemon calls = %+v, want run %d sent on", testDaemon.calls, l.run.ID)
	}
	if a := m.(app); a.takeover.open || a.modal.Active() {
		t.Error("continue on a finished step opened something instead of resuming")
	}
	if sr, _ := s.GetStepRun(ctx, l.stepRun.ID); sr.Deliverable != "PR #8" {
		t.Errorf("deliverable = %q, want the session's own hand-off kept", sr.Deliverable)
	}
}

// "hand the step back" starts a runner with the step untouched, so it
// continues the same session headlessly.
func TestTakeoverHandBackResumesRunner(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunPaused)
	m = drive(t, m, refreshMsg{})
	m = takeoverBack(t, m, l, stepSessionRow(t, l, m).ID)

	m = drive(t, m, keyPress('2'))
	if !testDaemon.sentOn(l.run.ID) {
		t.Errorf("daemon calls = %+v, want run %d sent on", testDaemon.calls, l.run.ID)
	}
	sr, _ := s.GetStepRun(ctx, l.stepRun.ID)
	if sr.Finished() || sr.SessionExternalID != l.stepRun.SessionExternalID {
		t.Errorf("step run = %+v, want it left unfinished on its session", sr)
	}
	if a := m.(app); !strings.Contains(a.status.text, "handed back") {
		t.Errorf("status = %+v, want a handed-back flash", a.status)
	}
}

// "rerun the step" clears the step run's session (runner.RestartStep's
// contract: the next runner starts the step over) and starts a runner.
func TestTakeoverRerunClearsStepSession(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunPaused)
	m = drive(t, m, refreshMsg{})
	m = takeoverBack(t, m, l, stepSessionRow(t, l, m).ID)

	m = drive(t, m, keyPress('3'))
	waitFor(t, "step session cleared", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.SessionExternalID == "" && !sr.Finished()
	})
	if !testDaemon.sentOn(l.run.ID) {
		t.Errorf("daemon calls = %+v, want run %d sent on", testDaemon.calls, l.run.ID)
	}
	if a := m.(app); !strings.Contains(a.status.text, "rerun") {
		t.Errorf("status = %+v, want a rerun flash", a.status)
	}
}

// Typing fuzzy-filters the choice-stage rows, resets the cursor, and a
// digit picks the visible match.
func TestTakeoverPickerTypeToFilter(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunPaused)
	m = drive(t, m, refreshMsg{})
	m = takeoverBack(t, m, l, stepSessionRow(t, l, m).ID)
	if !m.(app).takeover.open {
		t.Fatal("picker did not open")
	}

	m = typeText(t, m, "rerun")
	a := m.(app)
	matches := a.takeover.matches()
	if len(matches) != 1 || matches[0].label != "rerun the step" {
		t.Fatalf("matches after typing rerun = %+v, want just rerun the step", matches)
	}
	if a.takeover.sel != 0 {
		t.Errorf("sel after typing = %d, want reset to 0", a.takeover.sel)
	}

	m = drive(t, m, keyPress('1'))
	if m.(app).takeover.open {
		t.Error("digit on the filtered match should pick and close")
	}
	waitFor(t, "step session cleared", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.SessionExternalID == "" && !sr.Finished()
	})
	if !testDaemon.sentOn(l.run.ID) {
		t.Errorf("daemon calls = %+v, want run %d sent on", testDaemon.calls, l.run.ID)
	}
}

// "abandon the run" cancels it; esc leaves it paused with a hint.
func TestTakeoverAbandonCancelsAndEscLeavesPaused(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunPaused)
	m = drive(t, m, refreshMsg{})
	row := stepSessionRow(t, l, m).ID

	m = takeoverBack(t, m, l, row)
	m = drive(t, m, esc())
	a := m.(app)
	if a.takeover.open || !strings.Contains(a.status.text, "stays paused") {
		t.Fatalf("picker open=%v status=%+v, want it closed with a stays-paused hint", a.takeover.open, a.status)
	}
	if run, _ := s.GetRun(ctx, l.run.ID); run.State != workflow.RunPaused {
		t.Fatalf("run state = %s after esc, want paused", run.State)
	}

	m = takeoverBack(t, m, l, row)
	m = drive(t, m, keyPress('4'))
	waitFor(t, "run cancelled", func() bool {
		run, err := s.GetRun(ctx, l.run.ID)
		return err == nil && run.State == workflow.RunCancelled
	})
	_ = m
}

// An agent still at work when the chat is left keeps the run paused, with
// no picker: nothing may drive the step under it.
func TestTakeoverLeftWhileWorkingKeepsRunPaused(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunPaused)
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	m = drive(t, m, keyPress('t'))
	if !tookOver(m).set() {
		t.Fatal("t did not open the step's conversation")
	}
	if err := s.SetSessionStatus(ctx, l.stepRun.SessionExternalID, task.SessionWorking); err != nil {
		t.Fatalf("SetSessionStatus: %v", err)
	}
	m = drive(t, m, m.(app).loadChatSession()())
	// A working session has a holder keeping its agent.
	held := m.(app)
	held.chat.sess.Holder = "h"
	m = leaveStepChat(t, held)
	a := m.(app)
	if a.mode != modeRun || a.takeover.open || !strings.Contains(a.status.text, "stays paused") {
		t.Errorf("mode=%v picker open=%v status=%+v, want the run view, no picker and a stays-paused flash", a.mode, a.takeover.open, a.status)
	}
	if run, _ := s.GetRun(ctx, l.run.ID); run.State != workflow.RunPaused {
		t.Errorf("run state = %s, want paused", run.State)
	}
}

// The picker is dropped when the run is no longer paused at that step by
// the time the session returns -- someone resumed it from the CLI, say.
func TestTakeoverReturnAfterRunMovedOnFlashes(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunPaused)
	m = drive(t, m, refreshMsg{})
	row := stepSessionRow(t, l, m).ID
	if ok, err := s.ClaimRun(ctx, l.run.ID); err != nil || !ok {
		t.Fatalf("ClaimRun = (%v, %v)", ok, err)
	}
	m = takeoverBack(t, m, l, row)
	a := m.(app)
	if a.takeover.open || !strings.Contains(a.status.text, "a runner already has it") {
		t.Errorf("picker open=%v status=%+v, want no picker and a note that a runner has the run", a.takeover.open, a.status)
	}
}

// `t` refuses what cannot be taken over: a gate (decide it instead), a step
// that already handed off, and a runner that will not stop.
func TestTakeoverRefusals(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	// The runner never lets go: the run is paused, but the flash says the
	// runner is still there, and no session is resumed.
	prevTimeout, prevPoll := runnerStopTimeout, runnerStopPoll
	runnerStopTimeout, runnerStopPoll = 30*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { runnerStopTimeout, runnerStopPoll = prevTimeout, prevPoll })
	m = drive(t, m, keyPress('t'))
	a := m.(app)
	if !a.status.isErr || !strings.Contains(a.status.text, "has not stopped") || a.mode == modeChat {
		t.Errorf("status = %+v, mode = %v; want a runner-not-stopped error and no chat", a.status, a.mode)
	}
	if run, _ := s.GetRun(ctx, l.run.ID); run.State != workflow.RunPaused {
		t.Errorf("run state = %s, want paused even though the takeover gave up", run.State)
	}

	// A step that handed off: p resumes, t has nothing to take.
	if err := s.FinishStepRun(ctx, l.stepRun.ID, "done", ""); err != nil {
		t.Fatalf("FinishStepRun: %v", err)
	}
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress('t'))
	if a := m.(app); !strings.Contains(a.status.text, "already handed off") {
		t.Errorf("status = %+v, want an already-handed-off refusal", a.status)
	}

	// A gate: approve or reject instead.
	if _, err := s.CreateStepRun(ctx, workflow.StepRun{RunID: l.run.ID, StepID: l.gate.ID}); err != nil {
		t.Fatalf("CreateStepRun(gate): %v", err)
	}
	if err := s.SetRunState(ctx, l.run.ID, workflow.RunWaitingReview); err != nil {
		t.Fatalf("SetRunState: %v", err)
	}
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress('t'))
	if a := m.(app); !strings.Contains(a.status.text, "approve (a) or reject (x)") {
		t.Errorf("status = %+v, want a gate refusal pointing at a/x", a.status)
	}
	if m.(app).mode == modeChat {
		t.Error("a refused takeover opened the chat")
	}
}

// `r` on a paused run's step session from the session picker is the same
// takeover: the picker opens on leaving its conversation.
func TestResumeStepSessionOfPausedRunIsTakeover(t *testing.T) {
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunPaused)
	if err := s.SetSessionStatus(context.Background(), l.stepRun.SessionExternalID, task.SessionIdle); err != nil {
		t.Fatalf("SetSessionStatus: %v", err)
	}
	m = drive(t, m, refreshMsg{})
	m = stepR(t, m)
	if !m.(app).sessionPicker.open {
		t.Fatal("session picker not open")
	}
	m = drive(t, m, keyPress('1'))
	if got := tookOver(m); got != (takeoverRef{runID: l.run.ID, stepRunID: l.stepRun.ID}) {
		t.Fatalf("chat takeover = %+v, want the step session opened as a takeover", got)
	}
	m = leaveStepChat(t, m)
	if !m.(app).takeover.open {
		t.Errorf("leaving the conversation did not offer the picker: %+v", m.(app).status)
	}
}
