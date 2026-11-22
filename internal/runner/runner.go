// Package runner drives one workflow run from step to step. The daemon
// (internal/runhost) runs one Runner per live run.
//
// The loop, from tend task #179:
//
//  1. Load the run and claim it (Store.ClaimRun). If current_step_run_id
//     points at an unfinished step run, that step is picked back up
//     (crash recovery) before anything else. An unfinished step run with
//     no session id is one nobody owns -- RestartStep cleared it after a
//     takeover -- and is started over under a fresh session instead.
//  2. Otherwise pick the next step from the previous step run's outcome
//     via the workflow's edges, read live -- there is no snapshot. No
//     edge for the outcome means the run is done.
//  3. An edge's max_iterations bounds how often the run may follow that
//     edge; exceeding it fails the run with a message saying so.
//  4. Agent steps: create the step run, render the prompt with the task,
//     cwd, Input, Feedback, Iteration and allowed Outcomes, and give it to
//     the step's agent (the Exec seam; the daemon's runs a session over
//     ACP) with a runner-built system prompt block
//     (workflow.StepSystemPrompt) stating the finish_step contract. On
//     exit the outcome and deliverable written by finish_step are read
//     back. A step that never called it is taken as "done" with the
//     stream's final text as its deliverable only when done is its sole
//     outcome; otherwise its session is nudged once to hand off
//     (workflow.NudgePrompt), and if it still does not, the run fails
//     naming the step and the outcomes it routes.
//  5. Gate steps: create the step run, set the run waiting_review, and
//     poll the step run until the TUI or CLI records a decision. A
//     message recorded with the decision reaches the next step as its
//     Feedback, alongside the reviewed deliverable as its Input.
//  6. paused and cancelled, written by the TUI or CLI, are honoured by
//     polling the run's state between steps and while a step runs.
//  7. A failed run retried (Retry: Store.RetryRun takes it back to paused
//     with the failure kept on the row) is re-entered the same way as a
//     crash, except that the failed step's session is told what went
//     wrong (workflow.RetryPrompt) instead of being settled from the log
//     it already failed on, and the step run picks up the model and
//     permission mode its step has now.
//
// Everything that shells out goes through Exec, so the transition logic
// is tested against a fake without claude on the machine.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/usage"
	"github.com/jwstover/tend/internal/workflow"
)

// Store is the slice of the persistence layer the runner needs -- the
// same "accept interfaces, return structs" convention as cli.Store and
// mcpserver.Store, satisfied by *store.Store.
type Store interface {
	GetRun(ctx context.Context, id int64) (workflow.Run, error)
	ClaimRun(ctx context.Context, id int64) (bool, error)
	SetRunState(ctx context.Context, id int64, st workflow.RunState) error
	FailRun(ctx context.Context, id int64, reason string) error

	GetWorkflow(ctx context.Context, id int64) (workflow.Workflow, error)
	ListSteps(ctx context.Context, workflowID int64) ([]workflow.Step, error)
	GetStep(ctx context.Context, id int64) (workflow.Step, error)
	OutgoingEdges(ctx context.Context, stepID int64) ([]workflow.Edge, error)
	GetTask(ctx context.Context, id int64) (task.Task, error)
	ListChildren(ctx context.Context, parentID int64) ([]task.Task, error)
	Blockers(ctx context.Context, taskID int64) ([]task.Task, error)

	CreateStepRun(ctx context.Context, sr workflow.StepRun) (workflow.StepRun, error)
	GetStepRun(ctx context.Context, id int64) (workflow.StepRun, error)
	ListStepRunsForRun(ctx context.Context, runID int64) ([]workflow.StepRun, error)
	FinishStepRun(ctx context.Context, id int64, outcome, deliverable string) error
	SetStepRunSession(ctx context.Context, id int64, externalID string) error
	SetStepRunSettings(ctx context.Context, id int64, agent, model, permissionMode, advisorModel string) error
	SetStepRunUsage(ctx context.Context, id int64, t usage.Tokens) error

	Close() error
}

// StepExec is one attempt at an agent step. Resume means the step run's
// session already exists and Prompt is the next turn of it rather than the
// first of a new one.
type StepExec struct {
	Run     workflow.Run
	StepRun workflow.StepRun
	TaskID  int64
	Prompt  string
	Resume  bool
	// Nudged marks the one follow-up turn for a step that did not hand off.
	Nudged bool
}

// ErrCannotRun marks a failure of an Exec that starting the step over would
// not mend: its agent cannot be run here, say. It fails the run.
var ErrCannotRun = errors.New("the step cannot be run")

// Releaser is an Exec that keeps something of a step run's between attempts.
// Release lets go of it once the step is over, failed or cancelled; a paused
// step keeps it.
type Releaser interface {
	Release(ctx context.Context, sr workflow.StepRun) error
}

// Accountant is an Exec that knows what a step run has used, all attempts
// together. Without one the step run's log is read.
type Accountant interface {
	Usage(ctx context.Context, sr workflow.StepRun) (usage.Tokens, error)
}

// Recoverer is an Exec whose step processes can outlive the runner that
// started them.
type Recoverer interface {
	// Recover deals with what an earlier runner left of the step run's
	// latest attempt: it waits for a process that is still running,
	// stopping it when ctx is cancelled as Run does, and reports what the
	// attempt left.
	Recover(ctx context.Context, req StepExec) (Recovery, error)
}

// Recovery is an earlier attempt as Recover found it. The zero value is
// "nothing known".
type Recovery struct {
	// Found reports that the attempt reached a result.
	Found  bool
	Result agent.HeadlessResult
	Nudged bool
	// LogOffset is where the latest attempt's output starts in the log,
	// which holds every attempt's.
	LogOffset int64
}

// Exec is the seam between the transition logic and the step's agent.
// Check reports whether steps can run at all; Run executes one attempt and
// returns how it ended, having recorded on the step run the id of the
// session it ran in. Run must honour ctx: cancelling it is how a pause or
// cancel stops a step.
type Exec interface {
	Check() error
	Run(ctx context.Context, req StepExec) (agent.HeadlessResult, error)
}

// Runner drives runs. Poll is how often it re-reads the run's state
// while a step is executing or a gate is waiting; Log receives a line per
// transition (the tmux pane and runner.log in production, a buffer in
// tests). Both are optional: the zero value polls every two seconds and
// logs nowhere.
type Runner struct {
	Store Store
	Exec  Exec
	Poll  time.Duration
	Log   io.Writer
	// Wake, when set, makes a wait look at the database at once rather
	// than at the next poll.
	Wake <-chan struct{}
	// KeepPaused makes a takeover leave a run alone that is no longer
	// running or waiting_review, as when it was paused just before. Without
	// it a takeover claims a paused run.
	KeepPaused bool
	// UsageLimitGrace is how long past a usage limit's reset time the
	// runner waits before resuming the step; zero means
	// DefaultUsageLimitGrace. UsageLimitFallback is the wait when the
	// agent did not say when the limit resets; zero means
	// DefaultUsageLimitFallback. Tests shrink both.
	UsageLimitGrace    time.Duration
	UsageLimitFallback time.Duration
	logMu              sync.Mutex
}

// DefaultUsageLimitGrace is the margin past a usage limit's reset time
// before a step resumes, so the first turn after the wait is not refused
// by a clock a few seconds behind the API's.
const DefaultUsageLimitGrace = 2 * time.Minute

// DefaultUsageLimitFallback is how long a step waits when it hit a usage
// limit but the stream carried no reset time (a bare 429).
const DefaultUsageLimitFallback = 5 * time.Minute

// UsageLimitResumePrompt is the turn sent to a step's session once the
// usage limit that cut it off has reset.
const UsageLimitResumePrompt = "Your previous turn was cut off by the account's usage limit, which has now reset. " +
	"Review where you left off and complete the step as originally instructed."

// DefaultPoll is how often the runner checks for a pause, cancel or gate
// decision when Runner.Poll is zero. A human writes those, so a couple of
// seconds is instant enough and keeps a waiting gate cheap.
const DefaultPoll = 2 * time.Second

// ResumePrompt is the turn sent to a step's existing session when the
// runner picks the step back up after dying mid-step. Deliberately short:
// the session already holds the real prompt and everything the agent did
// with it.
const ResumePrompt = "The previous attempt at this step was interrupted before it finished. " +
	"Review where you left off and complete the step as originally instructed."

// ErrAlreadyRunning is returned by Run when the run is already claimed
// and takeover was not requested: a second runner must not drive a run.
var ErrAlreadyRunning = errors.New("run is already being driven; use `tend workflow resume` if its runner died")

// ErrRunFailed is what Run returns after failing a run, so the process
// exits non-zero; the reason is on the run (workflow.Run.Error) and in
// the wrapping message.
var ErrRunFailed = errors.New("run failed")

// errInterrupted is the internal signal that a step stopped because the
// run was paused or cancelled from outside; Run then exits cleanly.
var errInterrupted = errors.New("run interrupted")

// Run drives runID until it ends, is paused or cancelled, or ctx is done.
// With takeover false only a pending or paused run can be entered
// (Store.ClaimRun, a compare-and-swap, so two runners racing for one run
// see exactly one winner). With takeover true a run left running or
// waiting_review by a runner that died is entered as it stands; the
// caller (`tend workflow resume`) is responsible for having checked that
// the old runner really is gone.
//
// A run that ends in failure returns an error wrapping ErrRunFailed after
// the reason has been recorded on the row. ctx being cancelled -- the
// runner itself being killed -- returns ctx.Err() with the run left
// exactly as it was, so a resume picks it up.
func (r *Runner) Run(ctx context.Context, runID int64, takeover bool) error {
	run, retryReason, err := r.claim(ctx, runID, takeover)
	if errors.Is(err, errInterrupted) {
		return nil
	}
	if err != nil {
		return err
	}
	wf, err := r.Store.GetWorkflow(ctx, run.WorkflowID)
	if err != nil {
		return r.fail(ctx, run, err.Error())
	}
	tk, err := r.Store.GetTask(ctx, run.TaskID)
	if err != nil {
		return r.fail(ctx, run, err.Error())
	}
	if err := r.Exec.Check(); err != nil {
		return r.fail(ctx, run, err.Error())
	}
	r.logf("run %d: %s on #%d (%s) in %s", run.ID, wf.Name, tk.ID, tk.Title, run.Cwd)
	if retryReason != "" {
		r.logf("run %d: retrying after failure: %s", run.ID, retryReason)
	}

	// A step in flight from a previous runner is finished first.
	var last *workflow.StepRun
	if run.CurrentStepRunID != nil {
		sr, err := r.Store.GetStepRun(ctx, *run.CurrentStepRunID)
		if err != nil {
			return r.fail(ctx, run, err.Error())
		}
		if !sr.Finished() {
			fin, err := r.resumeStep(ctx, run, tk, sr, retryReason)
			if err != nil {
				return r.stopped(ctx, run, err, &sr)
			}
			sr = fin
		}
		if sr.Finished() {
			// finish_step is called mid-session, so the process that handed
			// off may still be running. The next step waits for it.
			if _, err := r.recover(ctx, run, sr); err != nil {
				return r.stopped(ctx, run, err, &sr)
			}
			r.release(ctx, sr)
		}
		last = &sr
	}

	for {
		if err := r.checkRun(ctx, run.ID); err != nil {
			return r.stopped(ctx, run, err, nil)
		}
		next, input, feedback, err := r.nextStep(ctx, run, wf, last)
		if err != nil {
			return r.stopped(ctx, run, err, nil)
		}
		if next == nil {
			if err := r.Store.SetRunState(ctx, run.ID, workflow.RunDone); err != nil {
				return err
			}
			r.logf("run %d: done", run.ID)
			return nil
		}
		sr, err := r.startStep(ctx, run, wf, tk, *next, input, feedback)
		if err != nil {
			return r.stopped(ctx, run, err, &sr)
		}
		r.release(ctx, sr)
		last = &sr
	}
}

// claim takes the run for this runner, per Run's contract. The second
// result is the failure a retried run carried into the claim: RetryRun
// leaves workflow.Run.Error on the paused row and ClaimRun clears it, so
// the row is read once before the claim to catch it. Empty for any run
// that did not come here by way of a failure.
func (r *Runner) claim(ctx context.Context, runID int64, takeover bool) (workflow.Run, string, error) {
	before, err := r.Store.GetRun(ctx, runID)
	if err != nil {
		return workflow.Run{}, "", err
	}
	retryReason := before.Error
	if before.State.Terminal() {
		retryReason = ""
	}
	ok := false
	if !takeover || !r.KeepPaused {
		if ok, err = r.Store.ClaimRun(ctx, runID); err != nil {
			return workflow.Run{}, "", err
		}
	}
	run, err := r.Store.GetRun(ctx, runID)
	if err != nil {
		return workflow.Run{}, "", err
	}
	if ok {
		return run, retryReason, nil
	}
	if takeover && r.KeepPaused && run.State != workflow.RunRunning && run.State != workflow.RunWaitingReview {
		r.logf("run %d: %s; not taking it over", run.ID, run.State)
		return workflow.Run{}, "", errInterrupted
	}
	if run.State.Terminal() {
		return workflow.Run{}, "", fmt.Errorf("run %d: %w", runID, workflow.ErrRunEnded)
	}
	if !takeover {
		return workflow.Run{}, "", fmt.Errorf("run %d: %w", runID, ErrAlreadyRunning)
	}
	r.logf("run %d: taking over a run left %s", run.ID, run.State)
	// A gate answered while nobody was driving leaves the run waiting for
	// a review that has happened.
	if run.State == workflow.RunWaitingReview && run.CurrentStepRunID != nil {
		sr, err := r.Store.GetStepRun(ctx, *run.CurrentStepRunID)
		if err != nil {
			return workflow.Run{}, "", err
		}
		if sr.Finished() {
			if err := r.Store.SetRunState(ctx, run.ID, workflow.RunRunning); err != nil {
				return workflow.Run{}, "", err
			}
			run.State = workflow.RunRunning
		}
	}
	return run, "", nil
}

// nextStep resolves what runs after last: the workflow's first step in
// authoring order when nothing has run yet, else the target of the edge
// keyed on last's outcome. nil with no error means the run is done.
//
// What last hands forward is its deliverable, or its own input when the
// deliverable is empty -- a gate that approves passes along what it was
// reviewing. A forward edge (to a step later in authoring order) makes
// that the target's Input, whether or not the target has run before: a
// gate re-entered after a reject cycle reviews the new deliverable, not
// the one it already rejected. A loop-back edge (to an earlier step, or
// the step itself) is the reject-style case: the target keeps the Input
// it had and gets the hand-off as Feedback instead. Either way
// max_iterations bounds how often the target is reached over this edge:
// runs of the target that other edges (or its position as the first
// step) led to do not count, so a small bound on a rare `retry` route is
// not spent by the ordinary loop that visits the same step (tend task
// #213, run 62: a first retry refused because eight earlier visits came
// over `shipped` and `continue`).
//
// A gate is the exception on a forward edge: its deliverable is a human's
// message about what it reviewed, not a replacement for it (tend task
// #322, "approve with a message"). So the target gets the gate's own
// Input -- the deliverable under review -- as Input, and the message as
// Feedback; a gate decided with no message hands its Input on alone, as
// before. On a loop-back a gate behaves like any step: the message is the
// Feedback the earlier step reworks against.
func (r *Runner) nextStep(ctx context.Context, run workflow.Run, wf workflow.Workflow, last *workflow.StepRun) (*workflow.Step, string, string, error) {
	if last == nil {
		steps, err := r.Store.ListSteps(ctx, wf.ID)
		if err != nil {
			return nil, "", "", err
		}
		if len(steps) == 0 {
			return nil, "", "", fmt.Errorf("workflow %q has no steps", wf.Name)
		}
		return &steps[0], "", "", nil
	}

	edges, err := r.Store.OutgoingEdges(ctx, last.StepID)
	if err != nil {
		return nil, "", "", err
	}
	var edge *workflow.Edge
	for i := range edges {
		if edges[i].Outcome == last.Outcome {
			edge = &edges[i]
			break
		}
	}
	if edge == nil {
		if len(edges) > 0 {
			r.logf("run %d: outcome %q has no edge (the step routes %s); ending the run",
				run.ID, last.Outcome, strings.Join(outcomesOf(edges), ", "))
		}
		return nil, "", "", nil
	}
	next, err := r.Store.GetStep(ctx, edge.ToStepID)
	if err != nil {
		return nil, "", "", err
	}

	all, err := r.Store.ListStepRunsForRun(ctx, run.ID)
	if err != nil {
		return nil, "", "", err
	}
	prior := runsOf(all, next.ID)
	if via := edgeTraversals(all, *edge); edge.MaxIterations != nil && int64(via)+1 > *edge.MaxIterations {
		return nil, "", "", fmt.Errorf("step %q would run for the %s time via %q; the edge allows %d",
			next.Name, ordinal(via+1), last.Outcome, *edge.MaxIterations)
	}

	from, err := r.Store.GetStep(ctx, last.StepID)
	if err != nil {
		return nil, "", "", err
	}
	carry := last.Deliverable
	if carry == "" {
		carry = last.Input
	}
	if len(prior) > 0 && next.SortOrder <= from.SortOrder {
		return &next, prior[len(prior)-1].Input, carry, nil
	}
	if from.Kind == workflow.StepGate {
		return &next, last.Input, last.Deliverable, nil
	}
	return &next, carry, "", nil
}

// promptSubtasks reads the task's direct sub-tasks and each one's blockers
// into the shape a prompt template sees ({{.Subtasks}}), read fresh per
// step so a Dispatch-style step that runs again sees what the previous
// step finished. A task with no sub-tasks yields nil, which a template
// ranges over as nothing. IsBlocked is derived the way the MCP get_task
// output is: any blocker not yet done.
func (r *Runner) promptSubtasks(ctx context.Context, taskID int64) ([]workflow.PromptSubtask, error) {
	children, err := r.Store.ListChildren(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("listing sub-tasks of task %d: %w", taskID, err)
	}
	if len(children) == 0 {
		return nil, nil
	}
	out := make([]workflow.PromptSubtask, 0, len(children))
	for _, c := range children {
		blockers, err := r.Store.Blockers(ctx, c.ID)
		if err != nil {
			return nil, fmt.Errorf("listing blockers of sub-task %d: %w", c.ID, err)
		}
		ps := workflow.PromptSubtask{
			ID:        c.ID,
			Title:     c.Title,
			State:     string(c.State),
			IsBlocked: len(task.OpenBlockers(blockers)) > 0,
		}
		for _, b := range blockers {
			ps.DependsOn = append(ps.DependsOn, b.ID)
		}
		out = append(out, ps)
	}
	return out, nil
}

// startStep creates and runs one step run of step, returning it finished.
func (r *Runner) startStep(ctx context.Context, run workflow.Run, wf workflow.Workflow, tk task.Task, step workflow.Step, input, feedback string) (workflow.StepRun, error) {
	prior, err := r.priorRuns(ctx, run.ID, step.ID)
	if err != nil {
		return workflow.StepRun{}, err
	}
	edges, err := r.Store.OutgoingEdges(ctx, step.ID)
	if err != nil {
		return workflow.StepRun{}, err
	}
	subtasks, err := r.promptSubtasks(ctx, tk.ID)
	if err != nil {
		return workflow.StepRun{}, err
	}
	data := workflow.PromptData{
		Task:      workflow.PromptTask{ID: tk.ID, Title: tk.Title, Body: tk.BodyMD},
		Cwd:       run.Cwd,
		Input:     input,
		Feedback:  feedback,
		Iteration: int64(len(prior)) + 1,
		Outcomes:  outcomesOf(edges),
		Subtasks:  subtasks,
		Schedule:  r.promptSchedule(ctx, run.ID),
	}
	// A gate's prompt is optional reviewer text; an agent's is the whole
	// step, so it renders even when empty (an empty prompt is claude's
	// problem to report, not a reason to skip the step silently).
	var prompt string
	if step.Kind != workflow.StepGate || step.PromptMD != "" {
		prompt, err = workflow.RenderPrompt(step.PromptMD, data)
		if err != nil {
			return workflow.StepRun{}, fmt.Errorf("step %q prompt: %w", step.Name, err)
		}
	}

	sr := workflow.StepRun{
		RunID: run.ID, StepID: step.ID, PromptRendered: prompt, Agent: workflow.AgentOrDefault(step.Agent),
		Model: step.Model, PermissionMode: step.PermissionMode, AdvisorModel: step.AdvisorModel,
		Input: input, Feedback: feedback,
	}
	if step.Kind == workflow.StepGate {
		sr, err = r.Store.CreateStepRun(ctx, sr)
		if err != nil {
			return workflow.StepRun{}, err
		}
		return r.waitGate(ctx, run, step, sr)
	}

	// The hand-off contract goes in the system prompt, not prompt_md, so
	// no author has to remember it; recorded on the row like the prompt.
	sr.SystemPrompt = workflow.StepSystemPrompt(workflow.HandoffContext{
		TaskID: run.TaskID, Workflow: wf.Name, Step: step.Name, Iteration: data.Iteration, Outcomes: data.Outcomes,
		Agent: sr.Agent,
	})
	sr, err = r.Store.CreateStepRun(ctx, sr)
	if err != nil {
		return workflow.StepRun{}, err
	}
	r.logf("run %d: step %q (iteration %d) on %s", run.ID, step.Name, sr.Iteration, sr.Agent)
	// The step run is returned with an error too, so that its session can be
	// let go of.
	fin, err := r.execStep(ctx, run, tk, step, sr, prompt, false, false)
	if err != nil {
		return sr, err
	}
	return fin, nil
}

// resumeStep picks up a step run a previous runner left unfinished.
// A gate just goes back to waiting. An agent step run with no session id
// belongs to no attempt at all -- RestartStep cleared it, the other half
// of "rerun this step headlessly" after a takeover -- and is started over
// under a fresh session id before the log or the old session is even
// consulted. Otherwise a step whose log already holds a result event
// finished on its own after the runner died and is settled from that;
// failing that its session is continued (ResumePrompt), and if that
// session cannot be continued -- killed before claude ever wrote it --
// the step is likewise started over. Either way the restart is on the
// same step run, so the iteration count stays honest.
//
// retryReason is non-empty when the run got here by Retry rather than a
// crash: the step's log then holds the very result the runner failed on,
// so it is not consulted, and the session's next turn is
// workflow.RetryPrompt with the reason instead of ResumePrompt. Before
// either, the step run takes the model and permission mode its step has
// now (refreshSettings), so a step fixed after the failure runs fixed.
func (r *Runner) resumeStep(ctx context.Context, run workflow.Run, tk task.Task, sr workflow.StepRun, retryReason string) (workflow.StepRun, error) {
	step, err := r.Store.GetStep(ctx, sr.StepID)
	if err != nil {
		return workflow.StepRun{}, err
	}
	r.logf("run %d: resuming step %q (iteration %d)", run.ID, step.Name, sr.Iteration)
	if step.Kind == workflow.StepGate {
		return r.waitGate(ctx, run, step, sr)
	}
	// Before anything starts claude again: an attempt may still be running,
	// and two processes on one session would do the step twice.
	earlier, err := r.recover(ctx, run, sr)
	if err != nil {
		return workflow.StepRun{}, err
	}
	if fin, err := r.Store.GetStepRun(ctx, sr.ID); err != nil {
		return workflow.StepRun{}, err
	} else if fin.Finished() {
		return r.settle(ctx, run, tk, step, fin, earlier.Result, nil, earlier.Nudged)
	}
	if retryReason != "" {
		if sr, err = r.refreshSettings(ctx, run, step, sr); err != nil {
			return workflow.StepRun{}, err
		}
	}

	if sr.SessionExternalID == "" {
		r.logf("run %d: step %q has no session; starting it over", run.ID, step.Name)
		return r.startOver(ctx, run, tk, step, sr)
	}

	prompt := ResumePrompt
	if retryReason == "" {
		res, ok := earlier.Result, earlier.Found
		if !ok {
			res, ok = loggedResult(sr.LogPath, earlier.LogOffset)
		}
		if ok && !res.NoSession {
			r.logf("run %d: step %q had already finished; recording its result", run.ID, step.Name)
			return r.settle(ctx, run, tk, step, sr, res, nil, earlier.Nudged)
		}
	} else {
		edges, err := r.Store.OutgoingEdges(ctx, step.ID)
		if err != nil {
			return workflow.StepRun{}, err
		}
		prompt = workflow.RetryPrompt(step.Name, retryReason, outcomesOf(edges))
	}

	fin, err := r.execStep(ctx, run, tk, step, sr, prompt, true, false)
	if !errors.Is(err, errNoResult) {
		return fin, err
	}
	r.logf("run %d: step %q could not be resumed (%v); starting it over", run.ID, step.Name, err)
	return r.startOver(ctx, run, tk, step, sr)
}

// recover waits out, or reads, what an earlier runner's attempt at sr
// left, honouring a pause or cancel written meanwhile. It is zero for an
// Exec whose processes end with their runner.
func (r *Runner) recover(ctx context.Context, run workflow.Run, sr workflow.StepRun) (Recovery, error) {
	rec, ok := r.Exec.(Recoverer)
	if !ok {
		return Recovery{}, r.recordUsage(ctx, sr)
	}
	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupted := make(chan workflow.RunState, 1)
	go r.watchRun(stepCtx, run.ID, func(st workflow.RunState) {
		interrupted <- st
		cancel()
	})
	got, err := rec.Recover(stepCtx, StepExec{Run: run, StepRun: sr, TaskID: run.TaskID})
	cancel()
	select {
	case st := <-interrupted:
		r.logf("run %d: stopped an earlier attempt: run %s", run.ID, st)
		if st != workflow.RunPaused {
			r.release(ctx, sr)
		}
		return Recovery{}, errInterrupted
	default:
	}
	if ctx.Err() != nil {
		return Recovery{}, ctx.Err()
	}
	if err != nil {
		return got, err
	}
	return got, r.recordUsage(ctx, sr)
}

// recordUsage sets the step run's token total, asking the Exec, or else
// reading its log. It is called whenever an
// attempt has ended, by whichever runner sees that, and more than once does
// no harm. A log that cannot be read leaves the total as it was.
func (r *Runner) recordUsage(ctx context.Context, sr workflow.StepRun) error {
	if a, ok := r.Exec.(Accountant); ok {
		t, err := a.Usage(ctx, sr)
		if err != nil {
			r.logf("step run %d: token usage not recorded: %v", sr.ID, err)
			return nil
		}
		if t.IsZero() {
			return nil
		}
		return r.Store.SetStepRunUsage(ctx, sr.ID, t)
	}
	if sr.LogPath == "" {
		return nil
	}
	f, err := os.Open(sr.LogPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	u, err := usage.ParseStepLog(f)
	if err != nil {
		r.logf("step run %d: token usage not recorded: %v", sr.ID, err)
		return nil
	}
	t := usage.Tokens{
		Input: u.InputTokens, Output: u.OutputTokens,
		CacheCreation: u.CacheCreationTokens, CacheRead: u.CacheReadTokens,
	}
	if t.IsZero() {
		return nil
	}
	return r.Store.SetStepRunUsage(ctx, sr.ID, t)
}

// refreshSettings brings a step run's model, permission mode and advisor
// model up to date with its step's, for a retry. A run's other step runs
// keep what they ran with -- they are history -- but this one is about to
// run again, and the most common fix for a failed step (give it the
// permission mode it was denied without) lives on the step.
func (r *Runner) refreshSettings(ctx context.Context, run workflow.Run, step workflow.Step, sr workflow.StepRun) (workflow.StepRun, error) {
	agentName := workflow.AgentOrDefault(step.Agent)
	if workflow.AgentOrDefault(sr.Agent) == agentName && sr.Model == step.Model && sr.PermissionMode == step.PermissionMode && sr.AdvisorModel == step.AdvisorModel {
		return sr, nil
	}
	if err := r.Store.SetStepRunSettings(ctx, sr.ID, agentName, step.Model, step.PermissionMode, step.AdvisorModel); err != nil {
		return workflow.StepRun{}, err
	}
	r.logf("run %d: step %q now runs on %s with model %q, permission mode %q and advisor %q", run.ID, step.Name, agentName,
		orInherit(step.Model), orInherit(step.PermissionMode), orInherit(step.AdvisorModel))
	sr.Agent, sr.Model, sr.PermissionMode, sr.AdvisorModel = agentName, step.Model, step.PermissionMode, step.AdvisorModel
	return sr, nil
}

// orInherit names the stored "" the way the TUI and MCP tools do.
func orInherit(s string) string {
	if s == "" {
		return "inherit"
	}
	return s
}

// startOver runs an unfinished agent step run again from its recorded
// prompt in a new session, on the same row. The previous session stays as
// history.
func (r *Runner) startOver(ctx context.Context, run workflow.Run, tk task.Task, step workflow.Step, sr workflow.StepRun) (workflow.StepRun, error) {
	// Forgotten first, so that a runner dying here starts over too.
	if err := r.Store.SetStepRunSession(ctx, sr.ID, ""); err != nil {
		return workflow.StepRun{}, err
	}
	sr.SessionExternalID = ""
	// What ran it before is done with.
	r.release(ctx, sr)
	return r.execStep(ctx, run, tk, step, sr, sr.PromptRendered, false, false)
}

// release lets go of what the Exec keeps of a step run. A failure to is
// logged: the step is over whatever became of its session.
func (r *Runner) release(ctx context.Context, sr workflow.StepRun) {
	rel, ok := r.Exec.(Releaser)
	if !ok || sr.ID == 0 || ctx.Err() != nil {
		return
	}
	if err := rel.Release(ctx, sr); err != nil {
		r.logf("step run %d: ending its session: %v", sr.ID, err)
	}
}

// errNoResult marks an attempt that produced no result event at all --
// the process failed before claude got going -- as distinct from a step
// that ran and reported an error.
var errNoResult = errors.New("attempt produced no result")

// execStep runs one attempt of an agent step and settles the step run
// from what it left behind. While claude runs, the run's state is polled
// so a pause or cancel written by the TUI stops the process: cancelling
// ctx SIGTERMs it, and its session stays resumable either way. nudged
// marks the attempt as the one follow-up turn settle sends when a step
// exits without handing off, so settle does not send another.
func (r *Runner) execStep(ctx context.Context, run workflow.Run, tk task.Task, step workflow.Step, sr workflow.StepRun, prompt string, resume, nudged bool) (workflow.StepRun, error) {
	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupted := make(chan workflow.RunState, 1)
	go r.watchRun(stepCtx, run.ID, func(st workflow.RunState) {
		interrupted <- st
		cancel()
	})

	req := StepExec{Run: run, StepRun: sr, TaskID: tk.ID, Prompt: prompt, Resume: resume, Nudged: nudged}
	res, runErr := r.Exec.Run(stepCtx, req)
	cancel()

	select {
	case st := <-interrupted:
		r.logf("run %d: step %q stopped: run %s", run.ID, step.Name, st)
		if st != workflow.RunPaused {
			r.release(ctx, sr)
		}
		return workflow.StepRun{}, errInterrupted
	default:
	}
	if ctx.Err() != nil {
		return workflow.StepRun{}, ctx.Err()
	}
	// The Exec has recorded which session the attempt ran in.
	sr, err := r.Store.GetStepRun(ctx, sr.ID)
	if err != nil {
		return workflow.StepRun{}, err
	}
	if err := r.recordUsage(ctx, sr); err != nil {
		return workflow.StepRun{}, err
	}
	return r.settle(ctx, run, tk, step, sr, res, runErr, nudged)
}

// settle records how an attempt ended. An outcome already on the step
// run -- the agent called finish_step -- stands, whatever the process
// did afterwards. Otherwise the run fails, with a message that says
// which, when the stream never reached a result, claude reported an
// error, or tool calls were denied for want of a permission mode.
// Denials are checked even on a "success" result: a step that could not
// use its tools almost certainly did not do its job.
//
// A step that ran fine but never called finish_step is settled from the
// stream's final text as a "done" deliverable only when done is the one
// outcome it can have (workflow.FallbackAllowed). A step that routes
// anything else is nudged: its session gets one more turn
// (workflow.NudgePrompt, over the same crash-resume path) to hand off,
// on the same step run and without counting as an iteration. If that
// turn also ends without finish_step the run fails, naming the step and
// the outcomes it was supposed to return, rather than routing on a
// guessed "done" -- the same reasoning as the denials rule.
//
// A step cut off by the account's usage limit is not a failure: the run
// waits for the limit to reset and the same session is resumed
// (waitOutUsageLimit), so unattended runs survive a quota window.
func (r *Runner) settle(ctx context.Context, run workflow.Run, tk task.Task, step workflow.Step, sr workflow.StepRun, res agent.HeadlessResult, runErr error, nudged bool) (workflow.StepRun, error) {
	fin, err := r.Store.GetStepRun(ctx, sr.ID)
	if err != nil {
		return workflow.StepRun{}, err
	}
	if fin.Finished() {
		if res.PermissionDenials > 0 {
			r.logf("run %d: step %q finished with %s but %d tool call(s) were denied; set a permission mode on the step",
				run.ID, step.Name, fin.Outcome, res.PermissionDenials)
		} else {
			r.logf("run %d: step %q finished: %s", run.ID, step.Name, fin.Outcome)
		}
		return fin, nil
	}

	if !res.Found || res.NoSession {
		if errors.Is(runErr, ErrCannotRun) {
			return workflow.StepRun{}, fmt.Errorf("step %q: %w", step.Name, runErr)
		}
		if runErr == nil {
			runErr = agent.ErrNoResult
		}
		return workflow.StepRun{}, fmt.Errorf("step %q: %w: %w", step.Name, errNoResult, runErr)
	}
	if resetsAt, limited := res.UsageLimited(); limited {
		return r.waitOutUsageLimit(ctx, run, tk, step, sr, resetsAt, nudged)
	}
	text, err := res.ResultOrError()
	if err != nil {
		return workflow.StepRun{}, fmt.Errorf("step %q: %w", step.Name, err)
	}
	if res.PermissionDenials > 0 {
		return workflow.StepRun{}, fmt.Errorf("step %q: %d tool call(s) were denied; the step needs a permission mode it does not have",
			step.Name, res.PermissionDenials)
	}
	if runErr != nil {
		r.logf("run %d: step %q exited with an error after its result (%v); keeping the result", run.ID, step.Name, runErr)
	}

	edges, err := r.Store.OutgoingEdges(ctx, step.ID)
	if err != nil {
		return workflow.StepRun{}, err
	}
	outcomes := outcomesOf(edges)
	if !workflow.FallbackAllowed(outcomes) {
		routes := strings.Join(outcomes, ", ")
		if nudged {
			return workflow.StepRun{}, fmt.Errorf("step %q exited without calling finish_step, even after being asked to; it routes %s and the runner will not guess which",
				step.Name, routes)
		}
		r.logf("run %d: step %q exited without finish_step; it routes %s, so its session is asked once to hand off", run.ID, step.Name, routes)
		fin, err := r.execStep(ctx, run, tk, step, sr, workflow.NudgePrompt(step.Name, outcomes), true, true)
		if errors.Is(err, errNoResult) {
			// Not errNoResult to the caller: resumeStep would read that as
			// "the session cannot be continued" and start the step over.
			return workflow.StepRun{}, fmt.Errorf("step %q: its session could not be continued to hand off: %v", step.Name, err)
		}
		return fin, err
	}

	if err := r.Store.FinishStepRun(ctx, sr.ID, workflow.OutcomeDone, text); err != nil {
		return workflow.StepRun{}, err
	}
	r.logf("run %d: step %q finished without finish_step; recorded as %s", run.ID, step.Name, workflow.OutcomeDone)
	return r.Store.GetStepRun(ctx, sr.ID)
}

// waitOutUsageLimit holds a step its session's usage limit cut off: the
// run stays running while the runner sleeps until the limit resets
// (resetsAt plus UsageLimitGrace, or UsageLimitFallback from now when the
// agent gave no reset time), then resumes the step's own session with
// UsageLimitResumePrompt over the same path a crash resume takes. A pause
// or cancel during the wait stops it like it stops a step, and a resumed
// session that hits the limit again simply waits again. A daemon stopped
// mid-wait leaves the limited result as the step's last, so the next one
// lands back here (resumeStep -> settle).
func (r *Runner) waitOutUsageLimit(ctx context.Context, run workflow.Run, tk task.Task, step workflow.Step, sr workflow.StepRun, resetsAt time.Time, nudged bool) (workflow.StepRun, error) {
	wake := r.usageLimitWake(resetsAt, time.Now())
	r.logf("run %d: step %q hit the usage limit; resuming its session at %s",
		run.ID, step.Name, wake.Local().Format("Jan 2 15:04"))
	if err := r.sleepUntil(ctx, run.ID, wake); err != nil {
		// As for a step stopped while it runs: only a pause keeps the session.
		if cur, gerr := r.Store.GetRun(ctx, run.ID); errors.Is(err, errInterrupted) && gerr == nil && cur.State != workflow.RunPaused {
			r.release(ctx, sr)
		}
		return workflow.StepRun{}, err
	}
	r.logf("run %d: usage limit reset; resuming step %q", run.ID, step.Name)
	fin, err := r.execStep(ctx, run, tk, step, sr, UsageLimitResumePrompt, true, nudged)
	if !errors.Is(err, errNoResult) {
		return fin, err
	}
	r.logf("run %d: step %q could not be resumed (%v); starting it over", run.ID, step.Name, err)
	return r.startOver(ctx, run, tk, step, sr)
}

// usageLimitWake is when a step cut off by a usage limit resuming at
// resetsAt (zero when unknown) should resume, as of now.
func (r *Runner) usageLimitWake(resetsAt, now time.Time) time.Time {
	if resetsAt.IsZero() {
		fallback := r.UsageLimitFallback
		if fallback <= 0 {
			fallback = DefaultUsageLimitFallback
		}
		return now.Add(fallback)
	}
	grace := r.UsageLimitGrace
	if grace <= 0 {
		grace = DefaultUsageLimitGrace
	}
	return resetsAt.Add(grace)
}

// sleepUntil waits until wake, checking the run's state every poll so a
// pause or cancel ends the wait (errInterrupted), as does ctx.
func (r *Runner) sleepUntil(ctx context.Context, runID int64, wake time.Time) error {
	ticker := time.NewTicker(r.poll())
	defer ticker.Stop()
	for time.Now().Before(wake) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-r.Wake:
		}
		if err := r.checkRun(ctx, runID); err != nil {
			return err
		}
	}
	return nil
}

// waitGate parks the run at a gate step until someone records a decision
// on its step run (Store.FinishStepRun via the TUI or CLI), then takes the
// run back to running. A pause or cancel while waiting stops the wait.
func (r *Runner) waitGate(ctx context.Context, run workflow.Run, step workflow.Step, sr workflow.StepRun) (workflow.StepRun, error) {
	// A run taken over at its gate is waiting already, and writing that
	// again could undo a pause that has just landed.
	if run.State != workflow.RunWaitingReview {
		if err := r.Store.SetRunState(ctx, run.ID, workflow.RunWaitingReview); err != nil {
			return workflow.StepRun{}, err
		}
	}
	r.logf("run %d: gate %q is waiting for review", run.ID, step.Name)
	ticker := time.NewTicker(r.poll())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return workflow.StepRun{}, ctx.Err()
		case <-ticker.C:
		case <-r.Wake:
		}
		fin, err := r.Store.GetStepRun(ctx, sr.ID)
		if err != nil {
			return workflow.StepRun{}, err
		}
		if fin.Finished() {
			if err := r.Store.SetRunState(ctx, run.ID, workflow.RunRunning); err != nil {
				return workflow.StepRun{}, err
			}
			note := ""
			if strings.TrimSpace(fin.Deliverable) != "" {
				note = " (with a message for the next step)"
			}
			r.logf("run %d: gate %q decided: %s%s", run.ID, step.Name, fin.Outcome, note)
			return fin, nil
		}
		cur, err := r.Store.GetRun(ctx, run.ID)
		if err != nil {
			return workflow.StepRun{}, err
		}
		if cur.State != workflow.RunWaitingReview {
			r.logf("run %d: gate %q stopped waiting: run %s", run.ID, step.Name, cur.State)
			return workflow.StepRun{}, errInterrupted
		}
	}
}

// watchRun polls the run's state until ctx is done, calling stop once if
// the run leaves running -- paused or cancelled by the user, or ended by
// something else entirely. Store errors are skipped: a missed tick is
// caught by the next one.
func (r *Runner) watchRun(ctx context.Context, runID int64, stop func(workflow.RunState)) {
	ticker := time.NewTicker(r.poll())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.Wake:
		}
		cur, err := r.Store.GetRun(ctx, runID)
		if err != nil {
			continue
		}
		if cur.State != workflow.RunRunning {
			stop(cur.State)
			return
		}
	}
}

// checkRun refuses to start another step once the run has left running.
func (r *Runner) checkRun(ctx context.Context, runID int64) error {
	cur, err := r.Store.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	if cur.State != workflow.RunRunning {
		r.logf("run %d: %s; not starting another step", runID, cur.State)
		return errInterrupted
	}
	return nil
}

// stopped turns an error out of the loop into Run's result: an
// interrupt (paused/cancelled) and the runner's own ctx ending both
// leave the run as it is; anything else fails it.
func (r *Runner) stopped(ctx context.Context, run workflow.Run, err error, sr *workflow.StepRun) error {
	switch {
	case errors.Is(err, errInterrupted):
		return nil
	case ctx.Err() != nil:
		r.logf("run %d: runner interrupted; `tend workflow resume %d` picks the run back up", run.ID, run.ID)
		return ctx.Err()
	default:
		if sr != nil {
			r.release(ctx, *sr)
		}
		return r.fail(ctx, run, err.Error())
	}
}

// fail records reason on the run, logs it, and returns the ErrRunFailed
// the process exits with. A run that has meanwhile ended some other way
// (cancelled from the TUI as the step failed) keeps its own ending.
func (r *Runner) fail(ctx context.Context, run workflow.Run, reason string) error {
	r.logf("run %d: failed: %s", run.ID, reason)
	if err := r.Store.FailRun(ctx, run.ID, reason); err != nil && !errors.Is(err, workflow.ErrRunEnded) {
		return fmt.Errorf("%w: %s (and recording that: %v)", ErrRunFailed, reason, err)
	}
	return fmt.Errorf("run %d: %w: %s", run.ID, ErrRunFailed, reason)
}

// priorRuns is the step runs of stepID within the run so far, oldest
// first -- the iteration count and, for a loop-back, the input to keep.
func (r *Runner) priorRuns(ctx context.Context, runID, stepID int64) ([]workflow.StepRun, error) {
	all, err := r.Store.ListStepRunsForRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	return runsOf(all, stepID), nil
}

// runsOf filters a run's step runs (oldest first) down to those of stepID.
func runsOf(all []workflow.StepRun, stepID int64) []workflow.StepRun {
	var out []workflow.StepRun
	for _, sr := range all {
		if sr.StepID == stepID {
			out = append(out, sr)
		}
	}
	return out
}

// edgeTraversals counts how many of a run's step runs (oldest first) were
// reached over edge: a run of the target whose predecessor is a run of
// the source that ended with the edge's outcome. Steps run one at a time,
// so the step run before a target run is always the one whose outcome
// routed to it. This is the count max_iterations bounds.
func edgeTraversals(all []workflow.StepRun, edge workflow.Edge) int {
	n := 0
	for i := 1; i < len(all); i++ {
		prev := all[i-1]
		if all[i].StepID == edge.ToStepID && prev.StepID == edge.FromStepID && prev.Outcome == edge.Outcome {
			n++
		}
	}
	return n
}

func (r *Runner) poll() time.Duration {
	if r.Poll > 0 {
		return r.Poll
	}
	return DefaultPoll
}

func (r *Runner) logf(format string, args ...any) {
	if r.Log == nil {
		return
	}
	r.logMu.Lock()
	defer r.logMu.Unlock()
	fmt.Fprintf(r.Log, time.Now().Format("15:04:05")+" "+format+"\n", args...)
}

// loggedResult reads the result event out of a step's existing log from
// offset, for a step whose runner died after claude finished but before
// the outcome was recorded. A missing or unreadable log is simply no
// result.
func loggedResult(logPath string, offset int64) (agent.HeadlessResult, bool) {
	if logPath == "" {
		return agent.HeadlessResult{}, false
	}
	f, err := os.Open(logPath)
	if err != nil {
		return agent.HeadlessResult{}, false
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return agent.HeadlessResult{}, false
	}
	res, err := agent.ParseStream(f)
	if err != nil || !res.Found {
		return agent.HeadlessResult{}, false
	}
	return res, true
}

func outcomesOf(edges []workflow.Edge) []string {
	out := make([]string, 0, len(edges))
	for _, e := range edges {
		out = append(out, e.Outcome)
	}
	return out
}

// ordinal renders 1 as "1st", 2 as "2nd", and so on, for the
// max_iterations message.
func ordinal(n int) string {
	suffix := "th"
	switch {
	case n%100 >= 11 && n%100 <= 13:
	case n%10 == 1:
		suffix = "st"
	case n%10 == 2:
		suffix = "nd"
	case n%10 == 3:
		suffix = "rd"
	}
	return fmt.Sprintf("%d%s", n, suffix)
}
