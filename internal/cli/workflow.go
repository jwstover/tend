package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/workflow"
)

// WorkflowStore is the slice of the persistence layer `tend workflow`
// needs: the runner's own slice (the hidden `run` subcommand is the
// runner) plus what the scriptable commands read and write. Its own
// factory for the same reason MCPStoreFactory is: a different method set
// than the rest of the command tree.
type WorkflowStore interface {
	runner.Store
	RetryRun(ctx context.Context, id int64) error
	ListWorkflows(ctx context.Context) ([]workflow.Workflow, error)
	WorkflowByName(ctx context.Context, name string) (workflow.Workflow, error)
	ListEdges(ctx context.Context, workflowID int64) ([]workflow.Edge, error)
	CreateRun(ctx context.Context, workflowID, taskID int64, cwd string) (workflow.Run, error)
	ListActiveRuns(ctx context.Context) ([]workflow.Run, error)
	ListSessionsForTask(ctx context.Context, taskID int64) ([]task.Session, error)
	GetProject(ctx context.Context, id int64) (task.Project, error)
}

// WorkflowStoreFactory opens a WorkflowStore at the given database path.
type WorkflowStoreFactory func(ctx context.Context, dbPath string) (WorkflowStore, error)

// openWorkflowStore opens a WorkflowStore for the current command's --db.
type openWorkflowStore func(ctx context.Context) (WorkflowStore, error)

// The process edges of `tend workflow` behind seams, so the tests need not
// depend on whether the host has claude, or reach for the real tmux server.
var (
	checkClaude = agent.CheckInstalled
	// runnerAlive asks tmux whether the session of a runner started before
	// the daemon still exists. known is false when there is no way to ask
	// (no tmux, no config), so the caller says nothing rather than
	// reporting a runner gone that may well be there.
	runnerAlive = func(runID int64) (alive, known bool) {
		if !agent.TmuxInstalled() {
			return false, false
		}
		confPath, err := agent.WriteConfig()
		if err != nil {
			return false, false
		}
		return agent.HasSession(agent.RunnerSessionName(runID), confPath), true
	}
)

// newWorkflowCmd wires `tend workflow`: the scriptable surface over agent
// workflows (tend task #185), mirroring `tend projects`. With no
// subcommand it lists the workflows. Every change to a run goes to the
// daemon (run.* and approval.answer), as the TUI's does; reads come from
// the database. `run` is hidden: it is the tmux runner of the releases
// before the daemon, kept for runs they left behind.
func newWorkflowCmd(open openWorkflowStore, dbPath func() string) *cobra.Command {
	root := &cobra.Command{
		Use:     "workflow",
		Aliases: []string{"wf", "workflows"},
		Short:   "List, start, watch and steer agent workflow runs",
		Long: "Agent workflows are multi-step agent procedures a task can run headlessly. " +
			"Runs are driven by tend's daemon, which is started when needed. " +
			"With no subcommand, lists the " +
			"workflows with their step counts. Workflows themselves are authored in the TUI (W).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return listWorkflows(cmd, open) },
	}
	root.AddCommand(
		&cobra.Command{
			Use:   "ls",
			Short: "List workflows with their step counts",
			Args:  cobra.NoArgs,
			RunE:  func(cmd *cobra.Command, _ []string) error { return listWorkflows(cmd, open) },
		},
		newWorkflowStartCmd(open, dbPath),
		newWorkflowStatusCmd(open, dbPath),
		newWorkflowGateCmd(open, dbPath, workflow.OutcomeApprove),
		newWorkflowGateCmd(open, dbPath, workflow.OutcomeReject),
		newWorkflowDecideCmd(open, dbPath),
		newWorkflowPauseCmd(open, dbPath),
		newWorkflowResumeCmd(open, dbPath),
		newWorkflowRetryCmd(open, dbPath),
		newWorkflowCancelCmd(open, dbPath),
		newWorkflowLogsCmd(open, dbPath),
		newWorkflowRunCmd(open),
	)
	return root
}

// withWorkflowStore is withStore for the workflow store: open, run fn,
// close.
func withWorkflowStore(cmd *cobra.Command, open openWorkflowStore,
	fn func(context.Context, WorkflowStore) error) error {
	ctx := cmd.Context()
	s, err := open(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	return fn(ctx, s)
}

// --- ls -------------------------------------------------------------------

func listWorkflows(cmd *cobra.Command, open openWorkflowStore) error {
	return withWorkflowStore(cmd, open, func(ctx context.Context, s WorkflowStore) error {
		wfs, err := s.ListWorkflows(ctx)
		if err != nil {
			return err
		}
		if len(wfs) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "no workflows yet — create one in the TUI with W")
			return nil
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
		for _, wf := range wfs {
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", wf.ID, wf.Name, plural(wf.StepCount, "step"), wf.Description)
		}
		return w.Flush()
	})
}

// --- start ----------------------------------------------------------------

// newWorkflowStartCmd is the CLI counterpart of the TUI's `w` chord: the
// same checks (the workflow has steps, every prompt renders, claude is on
// $PATH), the same cwd default (the task's most recent session's
// directory, else its project's default, else the shell's), and run.start.
func newWorkflowStartCmd(open openWorkflowStore, dbPath func() string) *cobra.Command {
	var taskID int64
	var cwd string
	cmd := &cobra.Command{
		Use:   "start <workflow> --task <id> [--cwd <dir>]",
		Short: "Run a workflow on a task",
		Long: "Create a run of the named workflow on a task and return at once. The " +
			"daemon drives every step headlessly from there; `status` and `logs` " +
			"follow it. The working directory " +
			"defaults to the task's most recent session's, then its project's default, " +
			"then the current directory. A workflow name resolves but is never created.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withWorkflowStore(cmd, open, func(ctx context.Context, s WorkflowStore) error {
				wf, err := resolveWorkflow(ctx, s, joinArgs(args))
				if err != nil {
					return err
				}
				t, err := s.GetTask(ctx, taskID)
				if err != nil {
					return err
				}
				if err := checkRunnable(ctx, s, wf); err != nil {
					return err
				}
				dir, err := runCwd(ctx, s, t, cwd)
				if err != nil {
					return err
				}
				var runID int64
				if err := withRuns(dbPath(), func(runs RunControl) error {
					runID, err = runs.Start(ctx, wf.ID, t.ID, dir)
					return err
				}); err != nil {
					return fmt.Errorf("starting %s: %w", wf.Name, err)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "started run %d: %s on #%d in %s\n  %s\n",
					runID, wf.Name, t.ID, dir, followHint(runID))
				return nil
			})
		},
	}
	cmd.Flags().Int64Var(&taskID, "task", 0, "id of the task to run the workflow on (required)")
	cmd.Flags().StringVar(&cwd, "cwd", "", "working directory for the run's agent sessions")
	_ = cmd.MarkFlagRequired("task")
	return cmd
}

// resolveWorkflow looks a workflow up by name, falling back to its id for
// a numeric argument (the id `ls` prints), and turns a miss into a pointed
// error. Names resolve, never create -- the projects convention: a typo
// must say so, not quietly spawn a workflow.
func resolveWorkflow(ctx context.Context, s WorkflowStore, name string) (workflow.Workflow, error) {
	wf, err := s.WorkflowByName(ctx, name)
	if err == nil {
		return wf, nil
	}
	if !errors.Is(err, workflow.ErrWorkflowNotFound) && !errors.Is(err, workflow.ErrEmptyName) {
		return workflow.Workflow{}, err
	}
	if id, perr := strconv.ParseInt(strings.TrimSpace(name), 10, 64); perr == nil && id > 0 {
		if wf, err := s.GetWorkflow(ctx, id); err == nil {
			return wf, nil
		} else if !errors.Is(err, workflow.ErrWorkflowNotFound) {
			return workflow.Workflow{}, err
		}
	}
	return workflow.Workflow{}, fmt.Errorf(
		"no workflow named %q (`tend workflow ls` lists them; create one in the TUI with W)", name)
}

// checkRunnable is the TUI's pre-flight before a run is written: at least
// one step, every prompt renders (the runner would fail the run on the
// same error, but here a typo reads as an authoring problem rather than a
// failed run), and claude present.
func checkRunnable(ctx context.Context, s WorkflowStore, wf workflow.Workflow) error {
	steps, err := s.ListSteps(ctx, wf.ID)
	if err != nil {
		return err
	}
	if len(steps) == 0 {
		return fmt.Errorf("%s has no steps — add one in the TUI with W", wf.Name)
	}
	for _, st := range steps {
		if st.Kind == workflow.StepGate && st.PromptMD == "" {
			continue
		}
		if err := workflow.ValidatePrompt(st.PromptMD); err != nil {
			return fmt.Errorf("%s / %s: %w", wf.Name, st.Name, err)
		}
	}
	return checkClaude()
}

// runCwd resolves where the run's sessions start: the --cwd flag, made
// absolute against the shell's directory, or the same default the TUI
// offers -- the task's most recent session's directory (ListSessionsForTask
// is newest first), else its project's default, else the shell's own.
func runCwd(ctx context.Context, s WorkflowStore, t task.Task, flag string) (string, error) {
	if flag != "" {
		dir, err := filepath.Abs(task.NormalizeProjectCwd(flag))
		if err != nil {
			return "", fmt.Errorf("resolving %q: %w", flag, err)
		}
		return dir, nil
	}
	if sessions, err := s.ListSessionsForTask(ctx, t.ID); err == nil && len(sessions) > 0 && sessions[0].Cwd != "" {
		return sessions[0].Cwd, nil
	}
	if p, err := s.GetProject(ctx, t.ProjectID); err == nil && p.Cwd != "" {
		return p.Cwd, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("no cwd for the run: %w (pass --cwd)", err)
	}
	return dir, nil
}

// --- status ---------------------------------------------------------------

// newWorkflowStatusCmd prints the live runs -- id, workflow, task, state,
// current step, elapsed, and "runner gone" for a run left by a tmux runner
// that is no longer there -- or, given a run id,
// one run in full: its header, every step run in order with its outcome
// or live state, the error for a failed run, and the input a waiting gate
// is reviewing, so a gate can be decided from the shell with what the
// reviewer needs in front of them.
func newWorkflowStatusCmd(open openWorkflowStore, dbPath func() string) *cobra.Command {
	return &cobra.Command{
		Use:   "status [<run-id>]",
		Short: "Show live runs, or one run in full",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withWorkflowStore(cmd, open, func(ctx context.Context, s WorkflowStore) error {
				wakeDaemon(ctx, s, dbPath(), cmd.ErrOrStderr())
				if len(args) == 0 {
					return listActiveRuns(ctx, cmd.OutOrStdout(), s)
				}
				runID, err := parseRunID(args[0])
				if err != nil {
					return err
				}
				return showRun(ctx, cmd.OutOrStdout(), s, runID)
			})
		},
	}
}

func listActiveRuns(ctx context.Context, out io.Writer, s WorkflowStore) error {
	runs, err := s.ListActiveRuns(ctx)
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		fmt.Fprintln(out, "no live runs")
		return nil
	}
	now := time.Now()
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	for _, run := range runs {
		name := fmt.Sprintf("run %d", run.ID)
		if wf, err := s.GetWorkflow(ctx, run.WorkflowID); err == nil {
			name = wf.Name
		}
		step := ""
		if run.CurrentStepRunID != nil {
			if sr, err := s.GetStepRun(ctx, *run.CurrentStepRunID); err == nil {
				step = stepRunLabel(ctx, s, sr)
			}
		}
		fmt.Fprintf(w, "%d\t%s\t#%d\t%s\t%s\t%s%s\n", run.ID, name, run.TaskID, run.State, step,
			fmtDuration(runElapsed(run, now)), runnerNote(run))
	}
	return w.Flush()
}

func showRun(ctx context.Context, out io.Writer, s WorkflowStore, runID int64) error {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	name := fmt.Sprintf("workflow %d", run.WorkflowID)
	if wf, err := s.GetWorkflow(ctx, run.WorkflowID); err == nil {
		name = wf.Name
	}
	taskLine := fmt.Sprintf("#%d", run.TaskID)
	if t, err := s.GetTask(ctx, run.TaskID); err == nil {
		taskLine += " " + t.Title
	}
	fmt.Fprintf(out, "run %d: %s on %s\n", run.ID, name, taskLine)
	state := string(run.State)
	if run.State == workflow.RunFailed && run.Error != "" {
		state += ": " + run.Error
	}
	fmt.Fprintf(out, "state: %s%s\n", state, runnerNote(run))
	if run.State == workflow.RunFailed {
		fmt.Fprintf(out, "retry: %s\n", retryHint(run.ID))
	}
	fmt.Fprintf(out, "cwd: %s\n", run.Cwd)
	fmt.Fprintf(out, "started: %s (%s)\n", run.StartedAt.Local().Format("2006-01-02 15:04"),
		fmtDuration(runElapsed(run, time.Now())))
	if run.TmuxSession != "" {
		fmt.Fprintf(out, "runner: tmux -L %s attach -t %s\n", agent.SocketName, run.TmuxSession)
	}

	stepRuns, err := s.ListStepRunsForRun(ctx, runID)
	if err != nil {
		return err
	}
	if len(stepRuns) == 0 {
		fmt.Fprintln(out, "steps: none started yet")
		return nil
	}
	fmt.Fprintln(out, "steps:")
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	var waiting *workflow.StepRun
	for i, sr := range stepRuns {
		current := run.CurrentStepRunID != nil && *run.CurrentStepRunID == sr.ID
		status := sr.Outcome
		if !sr.Finished() {
			status = stepRunLiveState(run, current)
			if current && run.State == workflow.RunWaitingReview {
				waiting = &stepRuns[i]
			}
		}
		marker := " "
		if current {
			marker = ">"
		}
		fmt.Fprintf(w, "%s %d\t%s\t%s\t%s\n", marker, i+1, stepRunLabel(ctx, s, sr), status,
			fmtDuration(stepRunElapsed(sr, time.Now())))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if waiting != nil {
		edges, err := s.OutgoingEdges(ctx, waiting.StepID)
		if err != nil {
			return err
		}
		outcomes := make([]string, 0, len(edges))
		for _, e := range edges {
			outcomes = append(outcomes, e.Outcome)
		}
		fmt.Fprintf(out, "\nwaiting for review: %s\n", gateHint(run.ID, outcomes))
		if waiting.Input != "" {
			fmt.Fprintf(out, "input under review:\n%s\n", indent(waiting.Input, "  "))
		}
	}
	return nil
}

// stepRunLabel is the step's name with its iteration when it has run
// more than once in this run (a loop-back), or the step id when the step
// can no longer be read.
func stepRunLabel(ctx context.Context, s WorkflowStore, sr workflow.StepRun) string {
	name := fmt.Sprintf("step %d", sr.StepID)
	if st, err := s.GetStep(ctx, sr.StepID); err == nil {
		name = st.Name
	}
	if sr.Iteration > 1 {
		name += fmt.Sprintf(" #%d", sr.Iteration)
	}
	return name
}

// stepRunLiveState is what an unfinished step run is doing, read from the
// run: the current step is running, waiting for review, or paused with
// the run; an unfinished step run that is not current was interrupted.
func stepRunLiveState(run workflow.Run, current bool) string {
	if !current {
		return "interrupted"
	}
	switch run.State {
	case workflow.RunWaitingReview:
		return "waiting review"
	case workflow.RunPaused:
		return "paused"
	case workflow.RunRunning:
		return "running"
	}
	return string(run.State)
}

// gateHint is the command line `status <run-id>` prints under a waiting
// gate. It only names commands checkGate would accept for that gate:
// approve/reject when those are all the gate routes (or it has no edges,
// when either ends the run), otherwise one `decide` per routed outcome,
// the shell's counterpart of the run view's `o` picker. An outcome with
// whitespace in it (`request changes`, `ci red`) is quoted so the printed
// command survives shell word splitting as the single argument decide expects.
func gateHint(runID int64, outcomes []string) string {
	id := strconv.FormatInt(runID, 10)
	custom := slices.ContainsFunc(outcomes, func(o string) bool {
		return o != workflow.OutcomeApprove && o != workflow.OutcomeReject
	})
	if !custom {
		return "tend workflow approve " + id + " | reject " + id + " --feedback \"...\""
	}
	parts := make([]string, 0, len(outcomes))
	for _, o := range outcomes {
		parts = append(parts, "decide "+id+" "+shellWord(o))
	}
	return "tend workflow " + strings.Join(parts, " | ") + " [--feedback \"...\"]"
}

// shellWord returns s as one shell argument: bare when it has no
// whitespace, otherwise double-quoted with Go's escaping, which the shell
// reads the same way for the plain words outcomes are made of.
func shellWord(s string) string {
	if !strings.ContainsAny(s, " \t\n") {
		return s
	}
	return strconv.Quote(s)
}

// retryHint is the command line `status <run-id>` prints under a failed
// run: both ways back in, so the choice is visible where the failure is.
func retryHint(runID int64) string {
	id := strconv.FormatInt(runID, 10)
	return "tend workflow retry " + id + " (continue the step's session) | retry " + id + " --fresh (start the step over)"
}

// wakeDaemon makes sure a daemon is running when there is a run for it to
// drive, as one that was killed leaves. It never fails the command.
func wakeDaemon(ctx context.Context, s WorkflowStore, dbPath string, errOut io.Writer) {
	active, err := s.ListActiveRuns(ctx)
	if err != nil || !slices.ContainsFunc(active, func(r workflow.Run) bool {
		return r.TmuxSession == "" && r.State != workflow.RunPaused
	}) {
		return
	}
	if err := withRuns(dbPath, func(runs RunControl) error { return runs.Ping(ctx) }); err != nil {
		fmt.Fprintf(errOut, "warning: runs are not being driven: %v\n", err)
	}
}

// followHint is how `start` and `run-now` say a run is watched.
func followHint(runID int64) string {
	return fmt.Sprintf("tend workflow status %d to follow it; tend workflow logs %d -f to watch the step", runID, runID)
}

// runnerNote is the " (runner gone)" suffix for a run started before the
// daemon whose tmux session is gone while its state says it is being
// driven; "" otherwise, including when there is no way to ask tmux.
func runnerNote(run workflow.Run) string {
	if run.TmuxSession == "" || run.State != workflow.RunRunning && run.State != workflow.RunWaitingReview {
		return ""
	}
	if alive, known := runnerAlive(run.ID); known && !alive {
		return " (runner gone — tend workflow resume " + strconv.FormatInt(run.ID, 10) + ")"
	}
	return ""
}

// --- approve / reject -----------------------------------------------------

// newWorkflowGateCmd builds `approve` and `reject`: the shell's way to
// decide the gate a run is waiting at, approval.answer as the TUI's
// `a`/`A`/`x` send; the run routes on the outcome. --feedback is the
// gate's deliverable, and runner.nextStep hands it to the next step as
// its {{.Feedback}} either way: on a loop-back edge (the reject case) the
// target keeps its input and reworks against the text; on a forward edge
// (the usual approve) the text rides ALONGSIDE the reviewed deliverable,
// which stays the next step's {{.Input}} (tend task #322). So reject
// requires non-blank feedback, and approve leaves it out by default so
// the gate passes its input through alone, exactly as the TUI's `a`
// does. A gate whose edges route other outcomes is refused naming them,
// so a decision never silently ends the run for want of an edge.
func newWorkflowGateCmd(open openWorkflowStore, dbPath func() string, outcome string) *cobra.Command {
	var feedback string
	short := "Approve the gate a run is waiting at"
	usage := optionalFeedbackUsage
	if outcome == workflow.OutcomeReject {
		short = "Reject the gate a run is waiting at, with feedback for the step it loops back to"
		usage = "the gate's deliverable, handed to the step the reject edge loops back to as its {{.Feedback}}; must not be blank"
	}
	cmd := &cobra.Command{
		Use:   outcome + " <run-id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runID, err := parseRunID(args[0])
			if err != nil {
				return err
			}
			if outcome == workflow.OutcomeReject && strings.TrimSpace(feedback) == "" {
				return errors.New("reject needs --feedback with something in it: it is all the step it loops back to hears")
			}
			return settleGate(cmd, open, dbPath(), runID, outcome, feedback)
		},
	}
	cmd.Flags().StringVar(&feedback, "feedback", "", usage)
	if outcome == workflow.OutcomeReject {
		_ = cmd.MarkFlagRequired("feedback")
	}
	return cmd
}

// optionalFeedbackUsage is --feedback's help on approve and decide, where
// the flag may be left out.
const optionalFeedbackUsage = "optional message for the next step; becomes the gate's deliverable and reaches the step as its {{.Feedback}}, " +
	"alongside the reviewed deliverable as its {{.Input}} (on a loop-back edge, the step keeps its own input and reworks against the text); " +
	"omitted, the gate passes its input through alone as the TUI's `a` does"

// newWorkflowDecideCmd builds `decide <run-id> <outcome>`: approve/reject
// for a gate whose edges route other outcomes (a "Needs human" gate that
// routes continue and stop), the shell's counterpart of the run view's `o`
// picker. The outcome is normalized the way edges are stored, trimmed and
// lower-cased, and then takes the same path as approve, so the refusals
// are checkGate's: not waiting, not a gate, already decided, or an
// outcome the gate does not route, naming the ones it does. --feedback is
// the gate's deliverable exactly as on approve.
func newWorkflowDecideCmd(open openWorkflowStore, dbPath func() string) *cobra.Command {
	var feedback string
	cmd := &cobra.Command{
		Use:   "decide <run-id> <outcome>",
		Short: "Decide the gate a run is waiting at on any outcome its edges route",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			runID, err := parseRunID(args[0])
			if err != nil {
				return err
			}
			outcome, err := workflow.NormalizeOutcome(args[1])
			if err != nil {
				return err
			}
			return settleGate(cmd, open, dbPath(), runID, outcome, feedback)
		},
	}
	cmd.Flags().StringVar(&feedback, "feedback", "", optionalFeedbackUsage)
	return cmd
}

// settleGate is the body approve, reject and decide share: decideGate
// against the opened store, then one line naming the gate and outcome.
func settleGate(cmd *cobra.Command, open openWorkflowStore, dbPath string, runID int64, outcome, feedback string) error {
	return withWorkflowStore(cmd, open, func(ctx context.Context, s WorkflowStore) error {
		name, stepRunID, err := checkGate(ctx, s, runID, outcome)
		if err != nil {
			return err
		}
		if err := withRuns(dbPath, func(runs RunControl) error {
			return runs.Decide(ctx, runID, outcome, feedback)
		}); err != nil {
			// Someone else may have answered since checkGate looked.
			if sr, serr := s.GetStepRun(ctx, stepRunID); serr == nil && sr.Finished() {
				return fmt.Errorf("run %d: %s already decided: %s", runID, name, sr.Outcome)
			}
			return err
		}
		msg := fmt.Sprintf("run %d: %s %s", runID, name, outcome)
		if feedback != "" {
			msg += " with feedback"
		}
		fmt.Fprintln(cmd.OutOrStdout(), msg)
		return nil
	})
}

// checkGate returns the name and step run of the gate runID is waiting at, refusing,
// saying which: a run that has ended or is not waiting for review, a
// current step that is not a gate, a gate already decided, or an outcome
// the gate's edges do not route. The daemon has the last word, should the
// answer change in between.
func checkGate(ctx context.Context, s WorkflowStore, runID int64, outcome string) (string, int64, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return "", 0, err
	}
	if run.State.Terminal() {
		return "", 0, fmt.Errorf("run %d has already %s%s", runID, run.State, lastAnswer(ctx, s, runID))
	}
	if run.State != workflow.RunWaitingReview || run.CurrentStepRunID == nil {
		return "", 0, fmt.Errorf("run %d is %s, not waiting for review%s", runID, run.State, lastAnswer(ctx, s, runID))
	}
	sr, err := s.GetStepRun(ctx, *run.CurrentStepRunID)
	if err != nil {
		return "", 0, err
	}
	st, err := s.GetStep(ctx, sr.StepID)
	if err != nil {
		return "", 0, err
	}
	if st.Kind != workflow.StepGate {
		return "", 0, fmt.Errorf("run %d: the current step %s is not a gate", runID, st.Name)
	}
	if sr.Finished() {
		return "", 0, fmt.Errorf("run %d: %s already decided: %s", runID, st.Name, sr.Outcome)
	}
	edges, err := s.OutgoingEdges(ctx, st.ID)
	if err != nil {
		return "", 0, err
	}
	if len(edges) > 0 {
		outcomes := make([]string, 0, len(edges))
		for _, e := range edges {
			outcomes = append(outcomes, e.Outcome)
		}
		if !slices.Contains(outcomes, outcome) {
			return "", 0, fmt.Errorf("run %d: %s routes %s, not %s", runID, st.Name,
				strings.Join(outcomes, ", "), outcome)
		}
	}
	return st.Name, sr.ID, nil
}

// lastAnswer tells whoever comes too late what the run's latest gate was
// answered with, as "; check was already decided: approve", or "".
func lastAnswer(ctx context.Context, s WorkflowStore, runID int64) string {
	stepRuns, err := s.ListStepRunsForRun(ctx, runID)
	if err != nil {
		return ""
	}
	for _, sr := range slices.Backward(stepRuns) {
		if !sr.Finished() {
			continue
		}
		if st, err := s.GetStep(ctx, sr.StepID); err == nil && st.Kind == workflow.StepGate {
			return fmt.Sprintf("; %s was already decided: %s", st.Name, sr.Outcome)
		}
	}
	return ""
}

// --- pause / cancel -------------------------------------------------------

// newWorkflowPauseCmd pauses a live run: the daemon stops the step (its
// session stays resumable). A pending run has nothing to stop yet and an
// ended one nothing to pause; both are refused saying so.
func newWorkflowPauseCmd(open openWorkflowStore, dbPath func() string) *cobra.Command {
	return &cobra.Command{
		Use:   "pause <run-id>",
		Short: "Pause a live run, stopping the current step",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runID, err := parseRunID(args[0])
			if err != nil {
				return err
			}
			return withWorkflowStore(cmd, open, func(ctx context.Context, s WorkflowStore) error {
				run, err := s.GetRun(ctx, runID)
				if err != nil {
					return err
				}
				switch run.State {
				case workflow.RunRunning, workflow.RunWaitingReview:
					if err := withRuns(dbPath(), func(runs RunControl) error { return runs.Pause(ctx, runID) }); err != nil {
						return err
					}
					fmt.Fprintf(cmd.OutOrStdout(),
						"paused run %d (tend workflow resume %d to continue)\n",
						runID, runID)
					return nil
				case workflow.RunPaused:
					fmt.Fprintf(cmd.OutOrStdout(), "run %d is already paused\n", runID)
					return nil
				case workflow.RunPending:
					return fmt.Errorf("run %d has not been claimed by a runner yet", runID)
				}
				return fmt.Errorf("run %d has already %s", runID, run.State)
			})
		},
	}
}

// newWorkflowCancelCmd cancels a run, killing its step. Terminal is final:
// a run that has ended is refused.
func newWorkflowCancelCmd(open openWorkflowStore, dbPath func() string) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <run-id>",
		Short: "Cancel a run, killing the current step",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runID, err := parseRunID(args[0])
			if err != nil {
				return err
			}
			return withWorkflowStore(cmd, open, func(ctx context.Context, s WorkflowStore) error {
				run, err := s.GetRun(ctx, runID)
				if err != nil {
					return err
				}
				if run.State.Terminal() {
					return fmt.Errorf("run %d has already %s", runID, run.State)
				}
				if err := withRuns(dbPath(), func(runs RunControl) error { return runs.Cancel(ctx, runID) }); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "cancelled run %d\n", runID)
				return nil
			})
		},
	}
}

// --- run / resume ---------------------------------------------------------

// newWorkflowRunCmd is the runner the releases before the daemon hosted in
// tmux, one per run. Nothing starts it now. It drives a run to a terminal
// state (or a pause) and exits; its progress goes to stdout and to
// runner.log. SIGINT, SIGTERM and SIGHUP (what `tmux kill-session`
// delivers) cancel its context, which SIGTERMs the step's claude.
func newWorkflowRunCmd(open openWorkflowStore) *cobra.Command {
	var takeover bool
	cmd := &cobra.Command{
		Use:    "run <run-id>",
		Short:  "Drive one workflow run outside the daemon",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runID, err := parseRunID(args[0])
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()

			s, err := open(ctx)
			if err != nil {
				return err
			}
			defer s.Close()

			log, closeLog := runnerLog(runID, cmd.OutOrStdout())
			defer closeLog()
			dbPath, _ := cmd.Flags().GetString("db")
			r := &runner.Runner{Store: s, Exec: runner.ClaudeExec{DBPath: dbPath}, Log: log, Telemetry: true}
			return r.Run(ctx, runID, takeover)
		},
	}
	cmd.Flags().BoolVar(&takeover, "takeover", false,
		"re-enter a run left running or waiting by a runner that died")
	return cmd
}

// newWorkflowResumeCmd sends a paused run on, or hands the daemon one left
// by a tmux runner that died. A run that has ended, or whose runner is
// still alive, is refused with a message saying which.
func newWorkflowResumeCmd(open openWorkflowStore, dbPath func() string) *cobra.Command {
	return &cobra.Command{
		Use:   "resume <run-id>",
		Short: "Continue a paused run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runID, err := parseRunID(args[0])
			if err != nil {
				return err
			}
			return withWorkflowStore(cmd, open, func(ctx context.Context, s WorkflowStore) error {
				if _, err := s.GetRun(ctx, runID); err != nil {
					return err
				}
				if err := withRuns(dbPath(), func(runs RunControl) error {
					return runs.Resume(ctx, runID, false)
				}); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "resumed run %d\n  %s\n", runID, followHint(runID))
				return nil
			})
		},
	}
}

// newWorkflowRetryCmd re-enters a failed run at the step that failed. By
// default the failed step's session is continued and told what went wrong;
// --fresh starts the step over on a new session from its recorded prompt.
// Either way it is the same step run and iteration, and the step runs with
// the model and permission mode its step has now, so fixing the step first
// is enough. A run that has not failed is refused saying so (a paused one
// is `resume`d).
func newWorkflowRetryCmd(open openWorkflowStore, dbPath func() string) *cobra.Command {
	var fresh bool
	cmd := &cobra.Command{
		Use:   "retry <run-id> [--fresh]",
		Short: "Retry a failed run at the step that failed",
		Long: "Take a failed run back to the step that failed. " +
			"Without --fresh the step's existing claude session is continued with a turn that quotes the failure " +
			"(a step that ended without calling finish_step, or hit an error, picks up where it was). " +
			"With --fresh the step is started over from its recorded prompt on a new session. " +
			"Both keep the same step run and iteration, and both run the step with the model and permission mode " +
			"its step has now, so a step that failed on denied tool calls is fixed by setting its permission mode and retrying. " +
			"A failure with no step to retry (an edge's max_iterations exceeded, claude missing) is re-evaluated from where the run stood.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runID, err := parseRunID(args[0])
			if err != nil {
				return err
			}
			return withWorkflowStore(cmd, open, func(ctx context.Context, s WorkflowStore) error {
				run, err := s.GetRun(ctx, runID)
				if err != nil {
					return err
				}
				if run.State != workflow.RunFailed {
					return fmt.Errorf("run %d is %s: %w; only a failed run is retried (tend workflow resume for a paused one)",
						runID, run.State, workflow.ErrRunNotFailed)
				}
				if err := withRuns(dbPath(), func(runs RunControl) error {
					return runs.Retry(ctx, runID, fresh)
				}); err != nil {
					return err
				}
				how := "continuing the failed step's session"
				if fresh {
					how = "starting the failed step over"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "retrying run %d, %s\n  %s\n", runID, how, followHint(runID))
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&fresh, "fresh", false, "start the failed step over on a new session instead of continuing its session")
	return cmd
}

// --- helpers --------------------------------------------------------------

func parseRunID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("run id %q is not a positive integer", s)
	}
	return id, nil
}

// runElapsed is how long a run has been going, or took.
func runElapsed(run workflow.Run, now time.Time) time.Duration {
	if run.EndedAt != nil {
		return run.EndedAt.Sub(run.StartedAt)
	}
	return now.Sub(run.StartedAt)
}

// stepRunElapsed is how long a step run has been going, or took.
func stepRunElapsed(sr workflow.StepRun, now time.Time) time.Duration {
	if sr.EndedAt != nil {
		return sr.EndedAt.Sub(sr.StartedAt)
	}
	return now.Sub(sr.StartedAt)
}

// fmtDuration renders a duration the way a run's clock reads: seconds
// under a minute, minutes under an hour, hours and minutes past that.
func fmtDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func plural(n int64, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func indent(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}

// runnerLog tees the runner's progress to stdout and runner.log. A log
// file that cannot be opened just means stdout only; a stdout that is
// gone -- the tmux pane closed under a killed runner -- must not stop
// the file from being written, so write errors are ignored on both.
func runnerLog(runID int64, stdout io.Writer) (io.Writer, func()) {
	writers := []io.Writer{quietWriter{stdout}}
	closeLog := func() {}
	if path, err := agent.RunnerLogPath(runID); err == nil {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
				writers = append(writers, quietWriter{f})
				closeLog = func() { f.Close() }
			}
		}
	}
	return io.MultiWriter(writers...), closeLog
}

// quietWriter swallows write errors so one dead sink cannot silence the
// others in an io.MultiWriter.
type quietWriter struct{ w io.Writer }

func (q quietWriter) Write(p []byte) (int, error) {
	_, _ = q.w.Write(p)
	return len(p), nil
}
