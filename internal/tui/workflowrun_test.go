package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/workflow"
)

// stubClaudeInstalled makes the launch path believe claude is on $PATH
// for the duration of a test, whatever the host has.
func stubClaudeInstalled(t *testing.T) {
	t.Helper()
	prev := checkInstalled
	checkInstalled = func() error { return nil }
	t.Cleanup(func() { checkInstalled = prev })
}

// runnable stubs everything the pre-flight checks shell out for.
func runnable(t *testing.T) {
	t.Helper()
	stubClaudeInstalled(t)
}

// oneStepWorkflow authors a workflow with a single agent step carrying
// prompt, model and permission mode.
func oneStepWorkflow(t *testing.T, s *store.Store, name, prompt string) (workflow.Workflow, workflow.Step) {
	t.Helper()
	ctx := context.Background()
	w, err := s.CreateWorkflow(ctx, name, "")
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	st, err := s.AddStep(ctx, w.ID, "fix", workflow.StepAgent)
	if err != nil {
		t.Fatalf("AddStep: %v", err)
	}
	st.PromptMD, st.Model, st.PermissionMode = prompt, "opus", "acceptEdits"
	if err := s.UpdateStep(ctx, st); err != nil {
		t.Fatalf("UpdateStep: %v", err)
	}
	return w, st
}

// stepW presses `w` on the selected task and runs the resulting load by
// hand, the same "step once" idiom as stepR.
func stepW(t *testing.T, m tea.Model) tea.Model {
	t.Helper()
	m2, cmd := m.Update(keyPress('w'))
	if cmd == nil {
		t.Fatal("w did not produce a load command")
	}
	m3, _ := m2.Update(cmd())
	return m3
}

func TestRunWorkflowKeyWithNoWorkflowsFlashes(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	if _, err := s.AddTask(ctx, "do the thing"); err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	m = drive(t, m, refreshMsg{})

	m = stepW(t, m)
	a := m.(app)
	if a.wfRunPicker.open {
		t.Error("picker should not open with no workflows")
	}
	if !strings.Contains(a.status.text, "no workflows") {
		t.Errorf("status = %q, want a no-workflows hint", a.status.text)
	}
}

func TestRunWorkflowPickerOpensAndDismisses(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	tk, err := s.AddTask(ctx, "flaky scheduler test")
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	w, _ := oneStepWorkflow(t, s, "fix a bug", "Fix it.")
	if _, err := s.AddStep(ctx, w.ID, "ship", workflow.StepAgent); err != nil {
		t.Fatalf("AddStep: %v", err)
	}
	m = drive(t, m, refreshMsg{})

	m = stepW(t, m)
	a := m.(app)
	if !a.wfRunPicker.open {
		t.Fatal("picker not open with a workflow to pick")
	}
	if a.wfRunPickerTask.ID != tk.ID {
		t.Errorf("picker task = #%d, want #%d", a.wfRunPickerTask.ID, tk.ID)
	}
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"run workflow on", "flaky scheduler test", "fix a bug", "2 steps"} {
		if !strings.Contains(content, want) {
			t.Errorf("picker missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "runner") {
		t.Errorf("picker still marks multi-step workflows as needing the runner:\n%s", content)
	}

	m = drive(t, m, esc())
	if m.(app).wfRunPicker.open {
		t.Error("picker still open after esc")
	}
}

// Any graph runs now: a multi-step workflow with a gate reaches the cwd
// prompt, prefilled with the task's last session directory like a plain
// launch.
func TestRunWorkflowMultiStepPromptsForCwdWithLastSessionDir(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	tk, err := s.AddTask(ctx, "do the thing")
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	if _, err := s.CreateSession(ctx, tk.ID, "ext-1", "/tmp/last-work", tk.Title, ""); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	w, _ := oneStepWorkflow(t, s, "review loop", "Implement {{.Task.Title}}.")
	if _, err := s.AddStep(ctx, w.ID, "gate", workflow.StepGate); err != nil { // no prompt: allowed for a gate
		t.Fatalf("AddStep: %v", err)
	}
	runnable(t)
	m = drive(t, m, refreshMsg{})
	m = stepW(t, m)

	m = drive(t, m, keyPress('1'))
	a := m.(app)
	if a.promptKind != promptWorkflowCwd {
		t.Fatalf("promptKind = %v, status %+v; want promptWorkflowCwd", a.promptKind, a.status)
	}
	if a.wfRunPending == nil || a.wfRunPending.w.Name != "review loop" {
		t.Fatalf("wfRunPending = %+v, want the picked workflow", a.wfRunPending)
	}
	if a.prompt.Value() != "/tmp/last-work" {
		t.Errorf("prompt prefilled with %q, want the last session's cwd", a.prompt.Value())
	}

	m = drive(t, m, esc())
	a = m.(app)
	if a.promptKind != promptNone || a.wfRunPending != nil {
		t.Error("esc should close the prompt and drop the pending request")
	}
	if runs, _ := s.ListRunsForTask(ctx, tk.ID); len(runs) != 0 {
		t.Errorf("dismissing the prompt left %d runs", len(runs))
	}
}

// The acceptance path from the TUI's side: submitting the cwd writes a
// pending run, starts its runner, records the runner's tmux session, and
// returns to the TUI with a flash naming the run. No step run is written
// here -- that is the runner's job.
func TestRunWorkflowSubmitCreatesRunAndStartsRunner(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	tk, err := s.AddTask(ctx, "flaky scheduler test")
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	w, _ := oneStepWorkflow(t, s, "fix a bug", "Fix #{{.Task.ID}} in {{.Cwd}}.")
	runnable(t)
	m = drive(t, m, refreshMsg{})
	m = stepW(t, m)
	m = drive(t, m, enter()) // pick → cwd prompt

	a := m.(app)
	a.prompt.SetValue("/tmp/repo")
	m = drive(t, a, enter())
	a = m.(app)
	if a.promptKind != promptNone {
		t.Error("prompt still open after submit")
	}
	runs, err := s.ListRunsForTask(ctx, tk.ID)
	if err != nil {
		t.Fatalf("ListRunsForTask: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want one", runs)
	}
	run := runs[0]
	if run.WorkflowID != w.ID || run.Cwd != "/tmp/repo" || run.State != workflow.RunPending || run.TmuxSession != "" {
		t.Errorf("run = %+v, want pending on %s in /tmp/repo", run, w.Name)
	}
	if got := testDaemon.named("start"); len(got) != 1 {
		t.Errorf("daemon calls = %+v, want one start", testDaemon.calls)
	}
	if srs, _ := s.ListStepRunsForRun(ctx, run.ID); len(srs) != 0 {
		t.Errorf("the TUI wrote %d step runs; the runner owns those", len(srs))
	}
	if a.status.isErr || !strings.Contains(a.status.text, "fix a bug") || !strings.Contains(a.status.text, fmt.Sprintf("run %d", run.ID)) {
		t.Errorf("status = %+v, want a flash naming the workflow and the run", a.status)
	}
}

// A daemon that cannot be reached starts nothing, and the error is shown.
func TestRunWorkflowWithoutADaemon(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	tk, err := s.AddTask(ctx, "do the thing")
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	oneStepWorkflow(t, s, "fix a bug", "Fix it.")
	runnable(t)
	testDaemon.err = errors.New("the tend daemon failed to start")
	m = drive(t, m, refreshMsg{})
	m = stepW(t, m)
	m = drive(t, m, enter())
	m = drive(t, m, enter()) // accept the prefilled cwd

	a := m.(app)
	if !a.status.isErr || !strings.Contains(a.status.text, "failed to start") {
		t.Errorf("status = %+v, want the daemon's error", a.status)
	}
	if runs, _ := s.ListRunsForTask(ctx, tk.ID); len(runs) != 0 {
		t.Errorf("runs = %+v, want none", runs)
	}
}

// Pre-flight refusals happen at pick time, before the cwd prompt, and
// leave no run behind.
func TestRunWorkflowRefusals(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
		setup  func(t *testing.T)
		want   string
	}{
		{
			name:   "prompt does not render",
			prompt: "Fix {{.Task.Nope}}.",
			setup:  runnable,
			want:   "typo / fix",
		},
		{
			name:   "claude missing",
			prompt: "Fix it.",
			setup: func(t *testing.T) {
				testAgents.checkErr = errors.New("claude: not found")
			},
			want: "claude: not found",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			m, s := newTestApp(t)
			tk, err := s.AddTask(ctx, "do the thing")
			if err != nil {
				t.Fatalf("AddTask: %v", err)
			}
			oneStepWorkflow(t, s, "typo", tc.prompt)
			tc.setup(t)
			m = drive(t, m, refreshMsg{})
			m = stepW(t, m)
			m = drive(t, m, enter())

			a := m.(app)
			if a.promptKind != promptNone {
				t.Errorf("promptKind = %v, want none: a refused workflow must not reach the cwd prompt", a.promptKind)
			}
			if !a.status.isErr || !strings.Contains(a.status.text, tc.want) {
				t.Errorf("status = %+v, want an error flash mentioning %q", a.status, tc.want)
			}
			if runs, _ := s.ListRunsForTask(ctx, tk.ID); len(runs) != 0 {
				t.Errorf("a refused workflow created %d runs", len(runs))
			}
		})
	}
}

// A workflow with no steps is refused with a hint at the authoring view.
func TestRunWorkflowWithNoStepsIsRefused(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	if _, err := s.AddTask(ctx, "do the thing"); err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	if _, err := s.CreateWorkflow(ctx, "empty", ""); err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	runnable(t)
	m = drive(t, m, refreshMsg{})
	m = stepW(t, m)
	m = drive(t, m, enter())
	if a := m.(app); !a.status.isErr || !strings.Contains(a.status.text, "no steps") {
		t.Errorf("status = %+v, want a no-steps refusal", a.status)
	}
}

// Typing in the picker fuzzy-filters the workflows by name, resets the
// cursor, and the digit shortcuts and Enter follow the visible order;
// backspace widens again and an unmatched query says so.
func TestRunWorkflowPickerTypeToFilter(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	if _, err := s.AddTask(ctx, "do the thing"); err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	for _, name := range []string{"Simple One-shot", "Review then ship", "Triage"} {
		oneStepWorkflow(t, s, name, "Do it.")
	}
	m = drive(t, m, refreshMsg{})

	m = stepW(t, m)
	if got := wfRunPickerNames(m); len(got) != 3 {
		t.Fatalf("rows = %q, want all three workflows", got)
	}
	// Move the cursor first so the reset on typing is observable.
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.(app).wfRunPicker.sel != 1 {
		t.Fatalf("sel after down = %d, want 1", m.(app).wfRunPicker.sel)
	}

	// "sos" is a substring of nothing and an in-order match of one name.
	m = typeText(t, m, "sos")
	a := m.(app)
	if got := wfRunPickerNames(m); len(got) != 1 || got[0] != "Simple One-shot" {
		t.Fatalf("rows after typing sos = %q, want just Simple One-shot", got)
	}
	if a.wfRunPicker.sel != 0 {
		t.Errorf("sel after typing = %d, want reset to 0", a.wfRunPicker.sel)
	}
	content := ansi.Strip(m.View().Content)
	for _, want := range []string{"sos", "Simple One-shot"} {
		if !strings.Contains(content, want) {
			t.Errorf("picker missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "Triage") {
		t.Errorf("picker still lists a filtered-out workflow:\n%s", content)
	}

	m = typeText(t, m, "q")
	if got := wfRunPickerNames(m); len(got) != 0 {
		t.Fatalf("rows after typing sosq = %q, want none", got)
	}
	if content := ansi.Strip(m.View().Content); !strings.Contains(content, "no matching workflows") {
		t.Errorf("picker missing the no-match hint:\n%s", content)
	}
	// Enter with nothing to pick dismisses rather than running anything.
	m = drive(t, m, enter())
	if m.(app).wfRunPicker.open {
		t.Fatal("enter on an empty match list should close the picker")
	}

	// Open again: backspace widens, and a digit picks by visible index.
	m = stepW(t, m)
	m = typeText(t, m, "ship")
	if got := wfRunPickerNames(m); len(got) != 1 || got[0] != "Review then ship" {
		t.Fatalf("rows after typing ship = %q, want just Review then ship", got)
	}
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	if got := m.(app).wfRunPicker.query; got != "shi" {
		t.Fatalf("query after backspace = %q, want shi", got)
	}
	m = typeText(t, m, "p")
	runnable(t)
	m2, cmd := m.Update(keyPress('1'))
	if m2.(app).wfRunPicker.open {
		t.Fatal("digit should pick and close")
	}
	if cmd == nil {
		t.Fatal("digit did not start the runnable check")
	}
	if msg, ok := cmd().(workflowRunReadyMsg); !ok {
		t.Fatalf("picked message = %T, want workflowRunReadyMsg", cmd())
	} else if msg.req.w.Name != "Review then ship" {
		t.Errorf("picked %q, want the filtered hit Review then ship", msg.req.w.Name)
	}
}

// wfRunPickerNames is the picker's visible workflow names.
func wfRunPickerNames(m tea.Model) []string {
	var out []string
	for _, w := range m.(app).wfRunPicker.matches() {
		out = append(out, w.Name)
	}
	return out
}

// A step whose agent's adapter is missing offers to install it, then goes on
// to the cwd prompt.
func TestRunWorkflowOffersToInstallAnAdapter(t *testing.T) {
	m, s := newTestApp(t)
	if _, err := s.AddTask(context.Background(), "do the thing"); err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	oneStepWorkflow(t, s, "ship", "Fix it.")
	testAgents.install = "claude-agent-acp"
	m = drive(t, m, refreshMsg{})
	m = stepW(t, m)
	m = drive(t, m, enter())
	if a := m.(app); a.confirm == nil || a.promptKind != promptNone {
		t.Fatalf("confirm=%v prompt=%v, want to be asked about installing", a.confirm, a.promptKind)
	}
	m = drive(t, m, keyPress('y'))
	if a := m.(app); a.promptKind != promptWorkflowCwd || !slices.Equal(testAgents.installed, []string{"claude"}) {
		t.Errorf("prompt=%v installed=%v, want claude installed and the cwd asked for", a.promptKind, testAgents.installed)
	}
}

// `v` warns of a step whose agent cannot be run here.
func TestValidateWarnsOfAMissingAgent(t *testing.T) {
	m, s := newTestApp(t)
	oneStepWorkflow(t, s, "ship", "Fix it.")
	testAgents.checkErr = errors.New("claude is not on $PATH")
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress('W'))
	m = drive(t, m, keyPress('v'))
	a := m.(app)
	if len(a.wfProblems) != 1 || !strings.Contains(a.status.text, "claude is not on $PATH") {
		t.Errorf("problems=%v status=%+v, want the missing agent reported", a.wfProblems, a.status)
	}
}

// `o` moves a step to another agent, dropping what that one does not have.
func TestStepAgentPicker(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	_, step := oneStepWorkflow(t, s, "ship", "Fix it.")
	if err := s.SetStepModel(ctx, step.ID, "haiku"); err != nil {
		t.Fatalf("SetStepModel: %v", err)
	}
	m = drive(t, m, refreshMsg{})
	m = drive(t, m, keyPress('W'))
	m = drive(t, m, keyPress('l'))
	m = drive(t, m, keyPress('o'))
	m = drive(t, m, keyPress('2'))
	st, err := s.GetStep(ctx, step.ID)
	if err != nil {
		t.Fatalf("GetStep: %v", err)
	}
	if st.Agent != workflow.AgentCodex || st.Model != "" {
		t.Errorf("step = %+v (status %+v), want codex with claude's model dropped", st, m.(app).status)
	}
}
