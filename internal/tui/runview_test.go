package tui

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/jwstover/tend/internal/usage"

	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/vcs"
	"github.com/jwstover/tend/internal/workflow"
)

// stubRunnerAlive pins the liveness checks: whether the tmux session of a
// runner from before the daemon exists, and whether the daemon is still
// driving a run.
func stubRunnerAlive(t *testing.T, alive bool) {
	t.Helper()
	prev := runnerAlive
	runnerAlive = func(workflow.Run) bool { return alive }
	testDaemon.driving = alive
	t.Cleanup(func() { runnerAlive, testDaemon.driving = prev, false })
}

// liveRun is a run the runner has claimed and started a step of: a task,
// a two-step workflow (an agent step then a gate), the run in state st
// with the agent step's step run current and its session row written --
// exactly what the runner leaves mid-step.
type liveRun struct {
	tk      task.Task
	wf      workflow.Workflow
	agent   workflow.Step
	gate    workflow.Step
	run     workflow.Run
	stepRun workflow.StepRun
}

func newLiveRun(t *testing.T, s *store.Store, st workflow.RunState) liveRun {
	t.Helper()
	ctx := context.Background()
	tk, err := s.AddTask(ctx, "flaky scheduler test")
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	wf, err := s.CreateWorkflow(ctx, "ship it", "")
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	agent, err := s.AddStep(ctx, wf.ID, "implement", workflow.StepAgent)
	if err != nil {
		t.Fatalf("AddStep: %v", err)
	}
	gate, err := s.AddStep(ctx, wf.ID, "review", workflow.StepGate)
	if err != nil {
		t.Fatalf("AddStep: %v", err)
	}
	if _, err := s.SetEdge(ctx, agent.ID, "done", gate.ID, nil); err != nil {
		t.Fatalf("SetEdge: %v", err)
	}
	if _, err := s.SetEdge(ctx, gate.ID, "approve", agent.ID, nil); err != nil {
		t.Fatalf("SetEdge: %v", err)
	}
	if _, err := s.SetEdge(ctx, gate.ID, "reject", agent.ID, nil); err != nil {
		t.Fatalf("SetEdge: %v", err)
	}
	run, err := s.CreateRun(ctx, wf.ID, tk.ID, "/tmp/repo")
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if ok, err := s.ClaimRun(ctx, run.ID); err != nil || !ok {
		t.Fatalf("ClaimRun = (%v, %v)", ok, err)
	}
	sr, err := s.CreateStepRun(ctx, workflow.StepRun{
		RunID: run.ID, StepID: agent.ID, SessionExternalID: "step-sess", PromptRendered: "Fix it.",
	})
	if err != nil {
		t.Fatalf("CreateStepRun: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "step.jsonl")
	if err := s.SetStepRunLogPath(ctx, sr.ID, logPath); err != nil {
		t.Fatalf("SetStepRunLogPath: %v", err)
	}
	sr.LogPath = logPath
	if _, err := s.CreateStepRunSession(ctx, sr.ID, tk.ID, "step-sess", run.Cwd, "implement — "+tk.Title, ""); err != nil {
		t.Fatalf("CreateStepRunSession: %v", err)
	}
	if st != workflow.RunRunning {
		if err := s.SetRunState(ctx, run.ID, st); err != nil {
			t.Fatalf("SetRunState(%s): %v", st, err)
		}
	}
	run, err = s.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	return liveRun{tk: tk, wf: wf, agent: agent, gate: gate, run: run, stepRun: sr}
}

// atGate moves the live run on to its gate: the agent step finished, a
// gate step run current, the run waiting for review.
func (l *liveRun) atGate(t *testing.T, s *store.Store) {
	t.Helper()
	l.atGateWith(t, s, "PR #7")
}

// atGateWith is atGate with the deliverable the gate is handed as input.
func (l *liveRun) atGateWith(t *testing.T, s *store.Store, input string) {
	t.Helper()
	ctx := context.Background()
	if err := s.FinishStepRun(ctx, l.stepRun.ID, "done", input); err != nil {
		t.Fatalf("FinishStepRun: %v", err)
	}
	sr, err := s.CreateStepRun(ctx, workflow.StepRun{RunID: l.run.ID, StepID: l.gate.ID, Input: input})
	if err != nil {
		t.Fatalf("CreateStepRun(gate): %v", err)
	}
	if err := s.SetRunState(ctx, l.run.ID, workflow.RunWaitingReview); err != nil {
		t.Fatalf("SetRunState(waiting_review): %v", err)
	}
	l.stepRun = sr
	if l.run, err = s.GetRun(ctx, l.run.ID); err != nil {
		t.Fatalf("GetRun: %v", err)
	}
}

const stepLogFixture = `{"type":"system","subtype":"init","model":"claude-haiku-4-5-20251001","permissionMode":"acceptEdits"}
{"type":"assistant","message":{"content":[{"type":"text","text":"Looking at the scheduler."}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}
`

// openRun drives `v` on the selected task through to the run view.
func openRun(t *testing.T, m tea.Model) tea.Model {
	t.Helper()
	m = drive(t, m, keyPress('v'))
	if a := m.(app); a.mode != modeRun {
		t.Fatalf("mode = %v after v, status %+v; want the run view", a.mode, a.status)
	}
	return m
}

// --- poller ---------------------------------------------------------------

// pollRuns reports a change when a run moves -- state, current step, its
// log growing -- or ends, and nothing when the snapshot is unchanged.
func TestPollRunsReportsMovement(t *testing.T) {
	ctx := context.Background()
	_, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)

	snap, changed := pollRuns(ctx, s, nil)
	if !changed || len(snap) != 1 {
		t.Fatalf("first tick = (%v, %v), want a change with one live run", snap, changed)
	}
	if snap, changed = pollRuns(ctx, s, snap); changed {
		t.Error("an unchanged run reported a change")
	}

	// The step writes to its log.
	if err := os.WriteFile(l.stepRun.LogPath, []byte(stepLogFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if snap, changed = pollRuns(ctx, s, snap); !changed {
		t.Error("a growing step log did not report a change")
	}

	// The run moves to the gate: new current step and state.
	l.atGate(t, s)
	if snap, changed = pollRuns(ctx, s, snap); !changed {
		t.Error("a state/step change did not report a change")
	}
	if snap, changed = pollRuns(ctx, s, snap); changed {
		t.Error("an unchanged gate reported a change")
	}

	// The run ends and leaves the active set.
	if err := s.SetRunState(ctx, l.run.ID, workflow.RunCancelled); err != nil {
		t.Fatalf("SetRunState: %v", err)
	}
	if snap, changed = pollRuns(ctx, s, snap); !changed || len(snap) != 0 {
		t.Errorf("an ending run = (%v, %v), want a change and an empty snapshot", snap, changed)
	}
}

// --- gutter and detail ----------------------------------------------------

// A task with a running run and only a 'starting' step session reads
// working in the gutter, and one waiting at a gate with no session at all
// reads blocked -- the run's state, not the session rows, is what shows.
func TestListGutterShowsRunState(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	running := newLiveRun(t, s, workflow.RunRunning)
	gate, err := s.AddTask(ctx, "waiting on a review")
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	gateRun, err := s.CreateRun(ctx, running.wf.ID, gate.ID, "/tmp/repo")
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.SetRunState(ctx, gateRun.ID, workflow.RunWaitingReview); err != nil {
		t.Fatalf("SetRunState: %v", err)
	}

	m = drive(t, m, refreshMsg{})
	a := m.(app)
	if got := a.sessionStatus[running.tk.ID]; got != task.SessionWorking {
		t.Errorf("running run's task status = %q, want working", got)
	}
	if got := a.sessionStatus[gate.ID]; got != task.SessionBlocked {
		t.Errorf("gate run's task status = %q, want blocked", got)
	}
	content := ansi.Strip(m.View().Content)
	g := a.styles.Glyphs.Session
	for _, row := range strings.Split(content, "\n") {
		switch {
		case strings.Contains(row, running.tk.Title) && !strings.Contains(row, g[task.SessionWorking]):
			t.Errorf("running task's row has no working marker: %q", row)
		case strings.Contains(row, gate.Title) && !strings.Contains(row, g[task.SessionBlocked]):
			t.Errorf("gate task's row has no blocked marker: %q", row)
		}
	}
}

// The detail pane lists the task's runs under WORKFLOWS with the workflow,
// current step, state and -- for a run whose runner is gone -- says so.
func TestDetailPaneShowsWorkflowsSection(t *testing.T) {
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	// Only a runner from before the daemon, hosted in tmux, can be gone.
	if err := s.SetRunTmuxSession(context.Background(), l.run.ID, "tend-wf-1"); err != nil {
		t.Fatalf("SetRunTmuxSession: %v", err)
	}
	m = drive(t, m, tea.WindowSizeMsg{Width: 160, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress(']'))

	a := m.(app)
	if runs := a.runsCache[l.tk.ID]; len(runs) != 1 || runs[0].run.ID != l.run.ID || !runs[0].runnerGone {
		t.Fatalf("runsCache = %+v, want the live run marked runner-gone", runs)
	}
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"WORKFLOWS", "ship it", "implement", "running", "runner gone", "v to watch"} {
		if !strings.Contains(content, want) {
			t.Errorf("detail pane missing %q:\n%s", want, content)
		}
	}
}

// --- takeover guard -------------------------------------------------------

// `r` on a step session whose run is live and not paused is refused, so a
// second claude never lands on a transcript the runner still owns.
func TestResumeStepSessionRefusedWhileRunLive(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	m = drive(t, m, refreshMsg{})
	m = stepR(t, m)
	if !m.(app).sessionPicker.open {
		t.Fatal("session picker not open")
	}

	m = drive(t, m, keyPress('1'))
	a := m.(app)
	if !a.status.isErr || !strings.Contains(a.status.text, "pause the run first") {
		t.Errorf("status = %+v, want a refusal that says to pause the run", a.status)
	}

	// Paused: the guard lets the resume through to the claude/tmux check,
	// which is as far as a test can follow it.
	if err := s.SetRunState(ctx, l.run.ID, workflow.RunPaused); err != nil {
		t.Fatalf("SetRunState: %v", err)
	}
	prev := checkInstalled
	t.Cleanup(func() { checkInstalled = prev })
	m = drive(t, m, refreshMsg{})
	m = stepR(t, m)
	m = drive(t, m, keyPress('1'))
	if a := m.(app); a.status.isErr && strings.Contains(a.status.text, "pause the run first") {
		t.Errorf("status = %+v; a paused run's step session must not be refused by the guard", a.status)
	}
}

// --- run view -------------------------------------------------------------

// `v` opens the run view on a task's single run: the sidebar with that
// run, the step list with the current step, the log rendered from the
// step's stream-json, and `v` flipping to the raw lines.
func TestRunViewShowsStepsAndLog(t *testing.T) {
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	if err := os.WriteFile(l.stepRun.LogPath, []byte(stepLogFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	a := m.(app)
	if a.rv.runID != l.run.ID || len(a.rv.stepRuns) != 1 || a.rv.cursor != 0 || !a.rv.follow {
		t.Fatalf("run view = %+v, want run %d with its one step selected and followed", a.rv, l.run.ID)
	}
	if a.rv.focus != rvPaneSteps || len(a.rv.runs) != 1 || a.rv.runCursor != 0 {
		t.Fatalf("focus=%v runs=%d runCursor=%d, want the steps focused and the one run in the sidebar",
			a.rv.focus, len(a.rv.runs), a.rv.runCursor)
	}
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"RUNS", "#" + strconv.FormatInt(l.run.ID, 10),
		"RUN " + strconv.FormatInt(l.run.ID, 10), "ship it", "STEPS", "implement", "running",
		"LOG", "Looking at the scheduler.", "⚙ Bash: go test ./...", "following"} {
		if !strings.Contains(content, want) {
			t.Errorf("run view missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, `"type":"assistant"`) {
		t.Errorf("rendered view leaks raw JSON:\n%s", content)
	}

	m = drive(t, m, keyPress('v'))
	content = ansi.Strip(m.View().Content)
	if !strings.Contains(content, `"type":"assistant"`) || !strings.Contains(content, "raw") {
		t.Errorf("raw toggle did not show the stream-json lines:\n%s", content)
	}

	// The log grows; the poll tick reloads the view and the tail appends.
	more := `{"type":"assistant","message":{"content":[{"type":"text","text":"All green."}]}}` + "\n"
	f, err := os.OpenFile(l.stepRun.LogPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(more); err != nil {
		t.Fatal(err)
	}
	f.Close()
	m = drive(t, m, keyPress('v'))
	m = drive(t, m, sessionsPolledMsg{changed: true})
	a = m.(app)
	if got := strings.Join(a.rv.log.rendered, "\n"); !strings.Contains(got, "Looking at the scheduler.") || !strings.HasSuffix(got, "All green.") {
		t.Errorf("tailed log = %q, want the earlier lines kept and the new one appended", got)
	}

	// esc leaves for the list.
	m = drive(t, m, esc())
	if m.(app).mode != modeList {
		t.Error("esc did not leave the run view")
	}
}

// Long log lines wrap to the log pane rather than running off its edge:
// tab-indented code counts its tabs, and the lines are wrapped again when
// the terminal narrows, so a word at the end of a long line stays on
// screen either way.
func TestRunViewLogWrapsToPane(t *testing.T) {
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	long := "The scheduler drops the tick when the queue is empty, which is why the second worker never wakes up and the run parks forever on the gate ENDMARK"
	code := "\t\tif len(queue) == 0 {\n\t\t\treturn fmt.Errorf(\"scheduler: the queue drained before the second worker woke, so nothing ticks TABMARK\")"
	fixture := stepLogFixture +
		`{"type":"assistant","message":{"content":[{"type":"text","text":` + strconv.Quote(long) + `}]}}` + "\n" +
		`{"type":"assistant","message":{"content":[{"type":"text","text":` + strconv.Quote(code) + `}]}}` + "\n"
	if err := os.WriteFile(l.stepRun.LogPath, []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	check := func(width int) {
		t.Helper()
		content := ansi.Strip(m.View().Content)
		for _, want := range []string{"ENDMARK", "TABMARK", "The scheduler drops the tick"} {
			if !strings.Contains(content, want) {
				t.Errorf("at width %d the log lost %q:\n%s", width, want, content)
			}
		}
		if strings.Contains(content, "\t") {
			t.Errorf("at width %d the view still carries a tab:\n%s", width, content)
		}
		for _, line := range strings.Split(content, "\n") {
			if w := ansi.StringWidth(line); w > width {
				t.Errorf("at width %d a view line is %d wide: %q", width, w, line)
			}
		}
	}
	check(140)

	// Narrowing the terminal wraps the log again to the smaller pane.
	m = drive(t, m, tea.WindowSizeMsg{Width: 96, Height: 40})
	check(96)
}

// A gate's pane wraps too: the INPUT it shows is the previous step's
// deliverable, often a long paragraph per line, and it must not be cut at
// the pane's edge.
func TestRunViewGateInputWrapsToPane(t *testing.T) {
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	l.atGateWith(t, s, "DISPATCH PASS 10 PRODUCED NO REVIEWABLE WAVE: the session was killed mid-flight and both implementing agents were stopped before committing, so the next pass starts from the holding commits GATEMARK\n\n\tfunc next() { return holding }")
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"gate is waiting for review", "INPUT", "DISPATCH PASS 10", "GATEMARK", "func next()"} {
		if !strings.Contains(content, want) {
			t.Errorf("gate pane lost %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "\t") {
		t.Errorf("gate pane still carries a tab:\n%s", content)
	}
	for _, line := range strings.Split(content, "\n") {
		if w := ansi.StringWidth(line); w > 140 {
			t.Errorf("a view line is %d wide: %q", w, line)
		}
	}
}

// `p` pauses a running run and resumes a paused one; `cc` cancels.
func TestRunViewPauseResumeCancel(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	m = drive(t, m, keyPress('p'))
	waitFor(t, "run paused", func() bool {
		run, err := s.GetRun(ctx, l.run.ID)
		return err == nil && run.State == workflow.RunPaused
	})
	m = drive(t, m, refreshMsg{})
	if a := m.(app); a.rv.run.State != workflow.RunPaused {
		t.Errorf("view state = %s, want paused after the reload", a.rv.run.State)
	}

	m = drive(t, m, keyPress('p'))
	if got := testDaemon.named("resume"); len(got) != 1 || got[0].runID != l.run.ID {
		t.Errorf("resume calls = %+v, want one for run %d", got, l.run.ID)
	}
	if a := m.(app); a.status.isErr || !strings.Contains(a.status.text, "resumed") {
		t.Errorf("status = %+v, want a resumed flash", a.status)
	}

	// A single c only arms the chord.
	if err := s.SetRunState(ctx, l.run.ID, workflow.RunRunning); err != nil {
		t.Fatalf("SetRunState: %v", err)
	}
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress('c'))
	if a := m.(app); !a.cancelPending {
		t.Fatal("first c did not arm the cancel chord")
	}
	if run, _ := s.GetRun(ctx, l.run.ID); run.State != workflow.RunRunning {
		t.Fatalf("a single c changed the run to %s", run.State)
	}
	m = drive(t, m, esc())
	if a := m.(app); a.cancelPending || a.mode != modeRun {
		t.Fatal("esc did not back out of the cancel chord in place")
	}
	m = drive(t, m, keyPress('c'))
	m = drive(t, m, keyPress('c'))
	waitFor(t, "run cancelled", func() bool {
		run, err := s.GetRun(ctx, l.run.ID)
		return err == nil && run.State == workflow.RunCancelled
	})
	_ = m
}

// failRun ends the live run as failed with reason and reloads the model
// so the run view has the failed state.
func failRun(t *testing.T, s *store.Store, m tea.Model, runID int64, reason string) tea.Model {
	t.Helper()
	if err := s.FailRun(context.Background(), runID, reason); err != nil {
		t.Fatalf("FailRun: %v", err)
	}
	return drive(t, m, refreshMsg{})
}

// `p` on a run that failed mid-step opens the retry picker: "retry the
// step" continues the step's session (runner.Retry with fresh false),
// "rerun the step" starts it over (fresh true), esc leaves the run failed
// without a call. The footer offers `p retry` for a failed run.
func TestRunViewRetryFailedRunPicker(t *testing.T) {
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = failRun(t, s, m, l.run.ID, `step "implement": 2 tool call(s) were denied by the permission mode`)
	m = openRun(t, m)
	if a := m.(app); a.rv.run.State != workflow.RunFailed {
		t.Fatalf("view state = %s, want failed", a.rv.run.State)
	}
	if content := ansi.Strip(m.View().Content); !strings.Contains(content, "p retry") {
		t.Errorf("footer does not offer p retry for a failed run:\n%s", content)
	}

	m = drive(t, m, keyPress('p'))
	a := m.(app)
	if !a.retry.open || a.retry.run.ID != l.run.ID || a.retry.stepRun.ID != l.stepRun.ID {
		t.Fatalf("retry picker = %+v, want it open on the failed step", a.retry)
	}
	if got := testDaemon.named("retry"); len(got) != 0 {
		t.Fatalf("opening the picker retried: %+v", got)
	}
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"retry implement", "failed", "1 retry the step", "2 rerun the step", "esc leave the run as it is"} {
		if !strings.Contains(content, want) {
			t.Errorf("retry picker missing %q:\n%s", want, content)
		}
	}

	// esc closes it with nothing done.
	m = drive(t, m, esc())
	a = m.(app)
	if got := testDaemon.named("retry"); a.retry.open || len(got) != 0 {
		t.Fatalf("after esc: picker open=%v, retries %+v; want closed and no call", a.retry.open, got)
	}
	if !strings.Contains(a.status.text, "stays failed") {
		t.Errorf("status = %+v, want a stays-failed hint", a.status)
	}

	// Enter on the highlighted first row continues the step's session.
	m = drive(t, m, keyPress('p'))
	m = drive(t, m, enter())
	a = m.(app)
	if got := testDaemon.named("retry"); len(got) != 1 || got[0].runID != l.run.ID || got[0].flag {
		t.Fatalf("retries = %+v, want one call for run %d with fresh=false", testDaemon.named("retry"), l.run.ID)
	}
	if a.retry.open || a.status.isErr || !strings.Contains(a.status.text, "retried") {
		t.Errorf("picker open=%v status=%+v, want it closed with a retried flash", a.retry.open, a.status)
	}

	// The stub leaves the run failed, so p offers the picker again; 2
	// starts the step over.
	m = drive(t, m, keyPress('p'))
	if !m.(app).retry.open {
		t.Fatal("second p did not reopen the picker")
	}
	m = drive(t, m, keyPress('2'))
	a = m.(app)
	if got := testDaemon.named("retry"); len(got) != 2 || got[1].runID != l.run.ID || !got[1].flag {
		t.Fatalf("retries = %+v, want a second call for run %d with fresh=true", testDaemon.named("retry"), l.run.ID)
	}
	if a.retry.open || a.status.isErr || !strings.Contains(a.status.text, "retried") {
		t.Errorf("picker open=%v status=%+v, want it closed with a retried flash", a.retry.open, a.status)
	}
}

// A run that failed with its current step already finished (routing
// failed: max_iterations exceeded, a prompt that would not render) has no
// session to continue, so `p` retries at once with no picker.
func TestRunViewRetryFinishedStepSkipsPicker(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, false)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	if err := s.FinishStepRun(ctx, l.stepRun.ID, "done", "PR #7"); err != nil {
		t.Fatalf("FinishStepRun: %v", err)
	}
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = failRun(t, s, m, l.run.ID, `edge "done" from "implement": max_iterations (3) exceeded`)
	m = openRun(t, m)

	m = drive(t, m, keyPress('p'))
	a := m.(app)
	if a.retry.open {
		t.Fatalf("retry picker opened for a finished step: %+v", a.retry)
	}
	if got := testDaemon.named("retry"); len(got) != 1 || got[0].runID != l.run.ID || got[0].flag {
		t.Fatalf("retries = %+v, want one call for run %d with fresh=false", testDaemon.named("retry"), l.run.ID)
	}
	if a.status.isErr || !strings.Contains(a.status.text, "retried") {
		t.Errorf("status = %+v, want a retried flash", a.status)
	}
}

// `a` and `x` decide the gate the run is waiting at through the same
// one-shot FinishStepRun the finish_step tool uses; a decision the gate's
// edges do not route is refused.
func TestRunViewGateDecision(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	l.atGate(t, s)
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	a := m.(app)
	if len(a.rv.stepRuns) != 2 || a.rv.cursor != 1 {
		t.Fatalf("run view = cursor %d over %d step runs, want the gate (2nd) selected", a.rv.cursor, len(a.rv.stepRuns))
	}
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"gate is waiting for review", "approve, reject", "PR #7", "waiting_review"} {
		if !strings.Contains(content, want) {
			t.Errorf("gate pane missing %q:\n%s", want, content)
		}
	}

	m = drive(t, m, keyPress('a'))
	waitFor(t, "gate approved", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.Finished() && sr.Outcome == "approve"
	})
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress('x'))
	if a := m.(app); !strings.Contains(a.status.text, "already decided") {
		t.Errorf("status = %+v, want a refusal for a decided gate", a.status)
	}
	if sr, _ := s.GetStepRun(ctx, l.stepRun.ID); sr.Outcome != "approve" {
		t.Errorf("gate outcome = %q after x, want the first decision to stand", sr.Outcome)
	}
}

// `x` on a waiting gate does not decide it outright: it opens a feedback
// modal, and the text submitted lands as the gate's deliverable -- what the
// runner hands the step the reject edge loops back to as {{.Feedback}}.
// esc backs out with the gate untouched.
func TestRunViewGateRejectAsksForFeedback(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	l.atGate(t, s)
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	if content := ansi.Strip(m.View().Content); !strings.Contains(content, "x reject with feedback") {
		t.Errorf("gate pane does not say reject asks for feedback:\n%s", content)
	}

	// esc cancels: no decision.
	m = drive(t, m, keyPress('x'))
	a := m.(app)
	if !a.modal.Active() || a.modal.kind != modalGateFeedback || !strings.Contains(a.modal.title, "reject review") {
		t.Fatalf("modal = %+v, want the gate feedback modal for the review gate", a.modal)
	}
	m = drive(t, m, esc())
	if m.(app).modal.Active() {
		t.Fatal("esc did not close the feedback modal")
	}
	if sr, _ := s.GetStepRun(ctx, l.stepRun.ID); sr.Finished() {
		t.Fatal("a cancelled reject decided the gate")
	}

	// Submitting records reject with the text as the deliverable.
	m = drive(t, m, keyPress('x'))
	m = typeText(t, m, "needs tests")
	m = drive(t, m, enter()) // newline, not submit
	m = typeText(t, m, "and a changelog entry")
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl})
	if m.(app).modal.Active() {
		t.Fatal("modal still active after submit")
	}
	waitFor(t, "gate rejected with feedback", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.Finished() && sr.Outcome == "reject" && sr.Deliverable == "needs tests\nand a changelog entry"
	})

	// The decided gate shows what it was told.
	m = drive(t, m, refreshMsg{})
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"gate decided: reject", "FEEDBACK", "needs tests"} {
		if !strings.Contains(content, want) {
			t.Errorf("decided gate pane missing %q:\n%s", want, content)
		}
	}
}

// A gate whose edges name other outcomes does not take an approve or
// reject its edges do not route; `a` opens the picker over the outcomes it
// does, as does `o` directly, and a pick records that outcome.
func TestRunViewGateOffersPickerForOtherOutcomes(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	edges, err := s.ListEdges(ctx, l.wf.ID)
	if err != nil {
		t.Fatalf("ListEdges: %v", err)
	}
	for _, e := range edges {
		if e.FromStepID == l.gate.ID {
			if err := s.DeleteEdge(ctx, e.ID); err != nil {
				t.Fatalf("DeleteEdge: %v", err)
			}
		}
	}
	for _, outcome := range []string{"ship", "hold", "reject"} {
		if _, err := s.SetEdge(ctx, l.gate.ID, outcome, l.agent.ID, nil); err != nil {
			t.Fatalf("SetEdge(%s): %v", outcome, err)
		}
	}
	l.atGate(t, s)
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	content := ansi.Strip(m.View().Content)
	if !strings.Contains(content, "o pick outcome") || strings.Contains(content, "a approve") {
		t.Errorf("gate pane should offer the picker and not an unrouted approve:\n%s", content)
	}

	// An unrouted approve opens the picker rather than deciding anything.
	// Outcomes list in the store's order (alphabetical).
	m = drive(t, m, keyPress('a'))
	a := m.(app)
	if !a.gatePicker.open || !strings.Contains(a.status.text, "routes hold, reject, ship") {
		t.Fatalf("picker open=%v status=%+v, want the picker with a note on what the gate routes", a.gatePicker.open, a.status)
	}
	content = ansi.Strip(m.View().Content)
	for _, want := range []string{"decide review", "1 hold", "2 reject", "3 ship", "asks for feedback"} {
		if !strings.Contains(content, want) {
			t.Errorf("gate picker missing %q:\n%s", want, content)
		}
	}
	if sr, _ := s.GetStepRun(ctx, l.stepRun.ID); sr.Finished() {
		t.Fatal("an unrouted approve finished the gate")
	}
	m = drive(t, m, esc())
	if m.(app).gatePicker.open {
		t.Fatal("esc did not close the picker")
	}

	// `o` opens it directly; ↓/↑ move (j/k are filter text in here); enter
	// picks the highlight (hold).
	m = drive(t, m, keyPress('o'))
	if !m.(app).gatePicker.open {
		t.Fatal("o did not open the picker")
	}
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	m = drive(t, m, enter())
	if a := m.(app); a.gatePicker.open || a.gatePicker.items != nil {
		t.Error("picker state not cleared after a pick")
	}
	waitFor(t, "gate decided as hold", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.Finished() && sr.Outcome == "hold" && sr.Deliverable == ""
	})
}

// Typing fuzzy-filters the gate's outcomes, resets the cursor, and a digit
// picks the visible match.
func TestGatePickerTypeToFilter(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	edges, err := s.ListEdges(ctx, l.wf.ID)
	if err != nil {
		t.Fatalf("ListEdges: %v", err)
	}
	for _, e := range edges {
		if e.FromStepID == l.gate.ID {
			if err := s.DeleteEdge(ctx, e.ID); err != nil {
				t.Fatalf("DeleteEdge: %v", err)
			}
		}
	}
	for _, outcome := range []string{"ship", "hold", "reject"} {
		if _, err := s.SetEdge(ctx, l.gate.ID, outcome, l.agent.ID, nil); err != nil {
			t.Fatalf("SetEdge(%s): %v", outcome, err)
		}
	}
	l.atGate(t, s)
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)
	m = drive(t, m, keyPress('o'))
	if !m.(app).gatePicker.open {
		t.Fatal("o did not open the picker")
	}

	m = typeText(t, m, "hol")
	a := m.(app)
	matches := a.gatePicker.matches()
	if len(matches) != 1 || matches[0] != "hold" {
		t.Fatalf("matches after typing hol = %v, want just hold", matches)
	}
	if a.gatePicker.sel != 0 {
		t.Errorf("sel after typing = %d, want reset to 0", a.gatePicker.sel)
	}

	m = drive(t, m, keyPress('1'))
	if m.(app).gatePicker.open {
		t.Error("digit on the filtered match should pick and close")
	}
	waitFor(t, "gate decided as hold", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.Finished() && sr.Outcome == "hold"
	})
}

// Picking reject from the picker goes through the same feedback modal as
// `x`; a pick on a gate that was decided meanwhile is dropped.
func TestRunViewGatePickerRejectAsksForFeedback(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	l.atGate(t, s)
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	m = drive(t, m, keyPress('o'))
	m = drive(t, m, keyPress('2')) // approve, reject: 2 is reject
	a := m.(app)
	if a.gatePicker.open || !a.modal.Active() || a.modal.kind != modalGateFeedback || a.modal.extra != "reject" {
		t.Fatalf("picker=%v modal=%+v, want the feedback modal for reject", a.gatePicker.open, a.modal)
	}

	// Someone else (the CLI) decides while the modal is open; the submit
	// must not overwrite or error out loudly.
	if err := s.FinishStepRun(ctx, l.stepRun.ID, "approve", ""); err != nil {
		t.Fatalf("FinishStepRun: %v", err)
	}
	m = drive(t, m, refreshMsg{})
	m = typeText(t, m, "too late")
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl})
	a = m.(app)
	if a.modal.Active() || !strings.Contains(a.status.text, "already decided") {
		t.Errorf("status = %+v, want the modal closed and a note that the gate was decided", a.status)
	}
	if sr, _ := s.GetStepRun(ctx, l.stepRun.ID); sr.Outcome != "approve" || sr.Deliverable != "" {
		t.Errorf("gate = %+v, want the earlier approve to stand", sr)
	}
}

// tend task #322: `A` on a waiting gate approves it with a message. It
// opens the same modal `x` does, titled for the approve, and the text
// submitted lands as the gate's deliverable -- what the runner hands the
// next step as {{.Feedback}} alongside the reviewed input. esc backs out
// with the gate untouched, and the pane advertises the key.
func TestRunViewGateApproveWithMessage(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	l.atGate(t, s)
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	if content := ansi.Strip(m.View().Content); !strings.Contains(content, "A approve with message") {
		t.Errorf("gate pane does not offer approve with message:\n%s", content)
	}

	// esc cancels: no decision.
	m = drive(t, m, keyPress('A'))
	a := m.(app)
	if !a.modal.Active() || a.modal.kind != modalGateFeedback || a.modal.extra != "approve" ||
		!strings.Contains(a.modal.title, "approve review") || !strings.Contains(a.modal.title, "message") {
		t.Fatalf("modal = %+v, want the gate message modal for approving the review gate", a.modal)
	}
	m = drive(t, m, esc())
	if m.(app).modal.Active() {
		t.Fatal("esc did not close the message modal")
	}
	if sr, _ := s.GetStepRun(ctx, l.stepRun.ID); sr.Finished() {
		t.Fatal("a cancelled approve decided the gate")
	}

	// Submitting records approve with the text as the deliverable.
	m = drive(t, m, keyPress('A'))
	m = typeText(t, m, "merge it, but squash the commits first")
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl})
	if a := m.(app); a.modal.Active() {
		t.Fatal("modal still active after submit")
	} else if !strings.Contains(a.status.text, "review: approve with a message") {
		t.Errorf("status = %+v, want it to say the approve carried a message", a.status)
	}
	waitFor(t, "gate approved with a message", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.Finished() && sr.Outcome == "approve" && sr.Deliverable == "merge it, but squash the commits first"
	})

	// The decided gate shows what the reviewer said.
	m = drive(t, m, refreshMsg{})
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"gate decided: approve", "FEEDBACK", "squash the commits"} {
		if !strings.Contains(content, want) {
			t.Errorf("decided gate pane missing %q:\n%s", want, content)
		}
	}
}

// ctrl+enter in the outcome picker decides on the highlighted outcome
// with a message, the picker's counterpart of `A` for a gate whose edges
// route outcomes beyond approve/reject.
func TestRunViewGatePickerDecidesWithMessage(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	edges, err := s.ListEdges(ctx, l.wf.ID)
	if err != nil {
		t.Fatalf("ListEdges: %v", err)
	}
	for _, e := range edges {
		if e.FromStepID == l.gate.ID {
			if err := s.DeleteEdge(ctx, e.ID); err != nil {
				t.Fatalf("DeleteEdge: %v", err)
			}
		}
	}
	for _, outcome := range []string{"continue", "stop"} {
		if _, err := s.SetEdge(ctx, l.gate.ID, outcome, l.agent.ID, nil); err != nil {
			t.Fatalf("SetEdge(%s): %v", outcome, err)
		}
	}
	l.atGate(t, s)
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)

	m = drive(t, m, keyPress('o'))
	if content := ansi.Strip(m.View().Content); !strings.Contains(content, "decide with a message") {
		t.Errorf("picker does not say how to attach a message:\n%s", content)
	}
	// continue is highlighted first (alphabetical); ctrl+enter asks for
	// the message instead of deciding outright.
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl})
	a := m.(app)
	if a.gatePicker.open || !a.modal.Active() || a.modal.kind != modalGateFeedback || a.modal.extra != "continue" ||
		!strings.Contains(a.modal.title, "continue review") {
		t.Fatalf("picker=%v modal=%+v, want the message modal for continue", a.gatePicker.open, a.modal)
	}
	if sr, _ := s.GetStepRun(ctx, l.stepRun.ID); sr.Finished() {
		t.Fatal("ctrl+enter decided the gate before the message was written")
	}
	m = typeText(t, m, "take the second option")
	drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl})
	waitFor(t, "gate decided as continue with a message", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.Finished() && sr.Outcome == "continue" && sr.Deliverable == "take the second option"
	})
}

// The detail pane's WORKFLOWS row for a run waiting at a gate wears the
// blocked glyph and points at the run view to decide it.
func TestDetailPaneHighlightsWaitingGate(t *testing.T) {
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	l.atGate(t, s)
	m = drive(t, m, tea.WindowSizeMsg{Width: 160, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress(']'))

	a := m.(app)
	content := ansi.Strip(m.View().Content)
	var row string
	for _, line := range strings.Split(content, "\n") {
		if strings.Contains(line, "ship it") && strings.Contains(line, "waiting_review") {
			row = line
		}
	}
	if row == "" {
		t.Fatalf("detail pane has no WORKFLOWS row for the waiting run:\n%s", content)
	}
	if glyph := a.styles.Glyphs.Session[task.SessionBlocked]; !strings.Contains(row, glyph) {
		t.Errorf("waiting gate row %q lacks the blocked glyph %q", row, glyph)
	}
	if !strings.Contains(row, "review") {
		t.Errorf("waiting gate row %q does not name the gate step", row)
	}
	if !strings.Contains(content, "v to review the waiting gate") {
		t.Errorf("detail pane hint does not point at the waiting gate:\n%s", content)
	}
}

// With several runs on a task, `v` opens the view straight onto the latest
// with every run in the sidebar; `h` reaches the sidebar, where j/k switch
// the watched run, and h/l walk runs → steps → log and back.
func TestRunViewSidebarSwitchesRuns(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	// Created after the live run, so it is the task's latest.
	latest, err := s.CreateRun(ctx, l.wf.ID, l.tk.ID, "/tmp/repo")
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.SetRunState(ctx, latest.ID, workflow.RunDone); err != nil {
		t.Fatalf("SetRunState: %v", err)
	}
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})

	m = openRun(t, m)
	a := m.(app)
	if a.rv.runID != latest.ID || a.rv.focus != rvPaneSteps {
		t.Fatalf("run %d focus %v after v, want the latest run %d with the steps focused", a.rv.runID, a.rv.focus, latest.ID)
	}
	if len(a.rv.runs) != 2 || a.rv.runCursor != 0 || a.rv.runs[0].run.ID != latest.ID || a.rv.runs[1].run.ID != l.run.ID {
		t.Fatalf("sidebar = %+v cursor %d, want both runs newest first with the cursor on the latest", a.rv.runs, a.rv.runCursor)
	}
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"RUNS", "#" + strconv.FormatInt(latest.ID, 10), "#" + strconv.FormatInt(l.run.ID, 10), "done"} {
		if !strings.Contains(content, want) {
			t.Errorf("run view missing %q:\n%s", want, content)
		}
	}

	// h reaches the sidebar; j switches to the older, running run.
	m = drive(t, m, keyPress('h'))
	if a := m.(app); a.rv.focus != rvPaneRuns {
		t.Fatalf("focus = %v after h, want the runs sidebar", a.rv.focus)
	}
	m = drive(t, m, keyPress('j'))
	a = m.(app)
	if a.rv.runID != l.run.ID || a.rv.runCursor != 1 || a.rv.focus != rvPaneRuns {
		t.Fatalf("run %d cursor %d focus %v after j, want the older run %d selected with the sidebar kept",
			a.rv.runID, a.rv.runCursor, a.rv.focus, l.run.ID)
	}
	if a.rv.run.State != workflow.RunRunning || len(a.rv.stepRuns) != 1 || !a.rv.follow {
		t.Fatalf("run view = %+v, want the running run loaded with its step followed", a.rv)
	}
	if content := ansi.Strip(m.View().Content); !strings.Contains(content, "RUN "+strconv.FormatInt(l.run.ID, 10)) {
		t.Errorf("steps pane does not name the switched-to run:\n%s", content)
	}

	// l walks right through the panes and stops at the log; h walks back.
	for _, want := range []rvPane{rvPaneSteps, rvPaneLog, rvPaneLog} {
		m = drive(t, m, keyPress('l'))
		if a := m.(app); a.rv.focus != want {
			t.Fatalf("focus = %v after l, want %v", a.rv.focus, want)
		}
	}
	for _, want := range []rvPane{rvPaneSteps, rvPaneRuns, rvPaneRuns} {
		m = drive(t, m, keyPress('h'))
		if a := m.(app); a.rv.focus != want {
			t.Fatalf("focus = %v after h, want %v", a.rv.focus, want)
		}
	}

	// esc from the sidebar leaves the view.
	m = drive(t, m, esc())
	if m.(app).mode != modeList {
		t.Error("esc did not leave the run view")
	}
}

// A task with no runs flashes instead of opening anything.
func TestViewRunWithNoRunsFlashes(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	if _, err := s.AddTask(ctx, "nothing ran here"); err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress('v'))
	a := m.(app)
	if a.mode != modeList || !strings.Contains(a.status.text, "no workflow runs") {
		t.Errorf("mode=%v status=%+v, want a no-runs flash in the list", a.mode, a.status)
	}
}

// runDiffApp opens the run view on a gate-waiting run whose task links a
// branch with a canned diff.
func runDiffApp(t *testing.T) (tea.Model, *store.Store, liveRun) {
	t.Helper()
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	l.atGate(t, s)
	if _, err := s.LinkBranch(ctx, l.tk.ID, "/r", "b"); err != nil {
		t.Fatal(err)
	}
	a := m.(app)
	a.vcs = &diffVCS{committed: map[string]vcs.Diff{"b": oneFile("a.go", 30, 3)}}
	m = drive(t, a, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)
	return m, s, l
}

func TestRunViewDiffTabSwitchesAndMoves(t *testing.T) {
	m, _, _ := runDiffApp(t)
	m = drive(t, m, keyPress('d'))
	a := m.(app)
	if a.rv.tab != rvTabDiff {
		t.Fatalf("tab = %v after d, want the diff", a.rv.tab)
	}
	if got := ansi.Strip(a.View().Content); !strings.Contains(got, "Diff +1 −0") {
		t.Errorf("diff tab bar lacks the summary:\n%s", got)
	}
	// l to the log pane, then the cursor keys are the diff pane's.
	m = drive(t, m, keyPress('l'))
	before := m.(app).rv.dp.cursor
	m = drive(t, m, keyPress('j'))
	if a := m.(app); a.rv.dp.cursor != before+1 || a.rv.focus != rvPaneLog {
		t.Errorf("cursor %d focus %v after j, want %d with the log pane kept", a.rv.dp.cursor, a.rv.focus, before+1)
	}
	// J jumps to a file header and Z folds: the same keys as the detail pane.
	m = drive(t, m, keyPress('Z'))
	if a := m.(app); len(a.rv.dp.folded) == 0 {
		t.Error("Z did not fold the files")
	}
	m = drive(t, m, keyPress('d'))
	if m.(app).rv.tab != rvTabLog {
		t.Error("d did not return to the log")
	}
}

func TestRunViewGateKeysDecideOnDiffTab(t *testing.T) {
	ctx := context.Background()
	m, s, l := runDiffApp(t)
	m = drive(t, m, keyPress('d'))
	m = drive(t, m, keyPress('l'))
	m = drive(t, m, keyPress('a'))
	waitFor(t, "gate approved from the diff tab", func() bool {
		sr, err := s.GetStepRun(ctx, l.stepRun.ID)
		return err == nil && sr.Finished() && sr.Outcome == "approve"
	})
	_ = m
}

func TestRunViewRejectOpensFeedbackOnDiffTab(t *testing.T) {
	m, _, _ := runDiffApp(t)
	m = drive(t, m, keyPress('d'))
	m = drive(t, m, keyPress('l'))
	m = drive(t, m, keyPress('x'))
	if a := m.(app); !a.modal.Active() {
		t.Errorf("x on the diff tab did not open the feedback modal; status %+v", a.status)
	}
}

func TestRunViewDiffNoLinkAndSwitchReloads(t *testing.T) {
	ctx := context.Background()
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	latest, err := s.CreateRun(ctx, l.wf.ID, l.tk.ID, "/tmp/repo")
	if err != nil {
		t.Fatal(err)
	}
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)
	m = drive(t, m, keyPress('d'))
	if got := ansi.Strip(m.View().Content); !strings.Contains(got, "no branch linked") {
		t.Errorf("unlinked task's diff tab lacks the message:\n%s", got)
	}
	if a := m.(app); a.rv.runID != latest.ID {
		t.Fatalf("watching run %d, want %d", a.rv.runID, latest.ID)
	}
	// Link a branch, then switch run in the sidebar: the diff reloads.
	if _, err := s.LinkBranch(ctx, l.tk.ID, "/r", "b"); err != nil {
		t.Fatal(err)
	}
	a := m.(app)
	a.vcs = &diffVCS{committed: map[string]vcs.Diff{"b": oneFile("a.go", 30, 3)}}
	m = a
	m = drive(t, m, keyPress('h'))
	m = drive(t, m, keyPress('j'))
	a = m.(app)
	if a.rv.runID != l.run.ID || a.rv.dp.state != diffReady {
		t.Errorf("run %d diff state %v after switching, want run %d with the diff reloaded", a.rv.runID, a.rv.dp.state, l.run.ID)
	}
}

func TestRunViewLogHeadingShowsStepUsage(t *testing.T) {
	stubRunnerAlive(t, true)
	m, s := newTestApp(t)
	l := newLiveRun(t, s, workflow.RunRunning)
	m = drive(t, m, tea.WindowSizeMsg{Width: 140, Height: 40})
	m = drive(t, m, refreshMsg{})
	m = openRun(t, m)
	if c := ansi.Strip(m.View().Content); strings.Contains(c, " tok") {
		t.Errorf("a step with no usage should show none:\n%s", c)
	}

	if err := s.SetStepRunUsage(context.Background(), l.stepRun.ID,
		usage.Tokens{Input: 1000, CacheCreation: 1000, CacheRead: 8000, Output: 500}); err != nil {
		t.Fatal(err)
	}
	m = drive(t, m, esc())
	m = openRun(t, m)
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"10.5k tok", "80% cached"} {
		if !strings.Contains(content, want) {
			t.Errorf("log heading missing %q:\n%s", want, content)
		}
	}
}
