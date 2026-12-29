// Package runhost is the daemon's workflow side (tend task #329): the
// rules behind the run.* and approval.* methods (control.go), the
// supervisor that drives live runs with internal/runner (host.go), and the
// wiring of both into the daemon (api.go).
package runhost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/wire"
	"github.com/jwstover/tend/internal/workflow"
)

// ControlStore is what changing a run reads and writes. *store.Store
// satisfies it, both the plain one and the one bound to a request's
// transaction.
type ControlStore interface {
	GetRun(ctx context.Context, id int64) (workflow.Run, error)
	CreateRun(ctx context.Context, workflowID, taskID int64, cwd string) (workflow.Run, error)
	SetRunState(ctx context.Context, id int64, st workflow.RunState) error
	RetryRun(ctx context.Context, id int64) error
	QueueRun(ctx context.Context, id int64) error
	GetWorkflow(ctx context.Context, id int64) (workflow.Workflow, error)
	ListSteps(ctx context.Context, workflowID int64) ([]workflow.Step, error)
	GetStep(ctx context.Context, id int64) (workflow.Step, error)
	OutgoingEdges(ctx context.Context, stepID int64) ([]workflow.Edge, error)
	GetTask(ctx context.Context, id int64) (task.Task, error)
	GetStepRun(ctx context.Context, id int64) (workflow.StepRun, error)
	SetStepRunSession(ctx context.Context, id int64, externalID string) error
	FinishStepRun(ctx context.Context, id int64, outcome, deliverable string) error
	ClaimSchedule(ctx context.Context, id int64, now time.Time) (workflow.ScheduleClaim, error)
	StartScheduleNow(ctx context.Context, id int64) (workflow.Run, error)
	GetApproval(ctx context.Context, id int64) (workflow.Approval, error)
	OpenApprovals(ctx context.Context, runID int64) ([]workflow.Approval, error)
	SetApprovalDevice(ctx context.Context, id int64, deviceID string) error
	StepRunSessions(ctx context.Context, stepRunID int64) ([]task.Session, error)
	EndSession(ctx context.Context, id int64) error
}

// Control changes runs. Every change is a write to the database: the
// supervisor acts on what it finds there. A refusal is a *wire.Error.
type Control struct {
	Store ControlStore
	// Driving reports that this process is working on the run. Nil is never.
	Driving func(runID int64) bool
	// TmuxRunner reports a runner started before the daemon that may still
	// be alive. Nil is never.
	TmuxRunner func(run workflow.Run) bool
}

func (c Control) driving(id int64) bool { return c.Driving != nil && c.Driving(id) }

// run loads a run, turning a missing one into not_found.
func (c Control) run(ctx context.Context, id int64) (workflow.Run, error) {
	run, err := c.Store.GetRun(ctx, id)
	if errors.Is(err, workflow.ErrRunNotFound) {
		return run, wire.Errorf(api.ErrNotFound, "%v", err)
	}
	return run, err
}

// live loads a run that has not ended.
func (c Control) live(ctx context.Context, id int64) (workflow.Run, error) {
	run, err := c.run(ctx, id)
	if err == nil && run.State.Terminal() {
		err = wire.Errorf(api.ErrEnded, "run %d has already %s", id, run.State)
	}
	return run, err
}

func (c Control) tmuxBusy(run workflow.Run) error {
	if c.TmuxRunner != nil && c.TmuxRunner(run) {
		return wire.Errorf(api.ErrBusy, "run %d: %v (tmux session %s)", run.ID, runner.ErrRunnerAlive, run.TmuxSession)
	}
	return nil
}

// Start creates a pending run of a workflow on a task.
func (c Control) Start(ctx context.Context, workflowID, taskID int64, cwd string) (int64, error) {
	if cwd == "" {
		return 0, wire.Errorf(api.ErrInvalid, "a run needs a working directory")
	}
	wf, err := c.Store.GetWorkflow(ctx, workflowID)
	if errors.Is(err, workflow.ErrWorkflowNotFound) {
		return 0, wire.Errorf(api.ErrNotFound, "%v", err)
	}
	if err != nil {
		return 0, err
	}
	if _, err := c.Store.GetTask(ctx, taskID); errors.Is(err, task.ErrTaskNotFound) {
		return 0, wire.Errorf(api.ErrNotFound, "%v", err)
	} else if err != nil {
		return 0, err
	}
	steps, err := c.Store.ListSteps(ctx, wf.ID)
	if err != nil {
		return 0, err
	}
	if len(steps) == 0 {
		return 0, wire.Errorf(api.ErrInvalid, "%s has no steps — add one in the TUI with W", wf.Name)
	}
	for _, st := range steps {
		if st.Kind == workflow.StepGate && st.PromptMD == "" {
			continue
		}
		if err := workflow.ValidatePrompt(st.PromptMD); err != nil {
			return 0, wire.Errorf(api.ErrInvalid, "%s / %s: %v", wf.Name, st.Name, err)
		}
	}
	run, err := c.Store.CreateRun(ctx, wf.ID, taskID, cwd)
	return run.ID, err
}

// StartSchedule starts a run of a schedule. With dueOnly it claims the due
// time (Store.ClaimSchedule), and skipped says why nothing started: that is
// a result, not a refusal, since the claim still moved the schedule on.
func (c Control) StartSchedule(ctx context.Context, id int64, dueOnly bool) (runID int64, skipped string, err error) {
	if !dueOnly {
		run, err := c.Store.StartScheduleNow(ctx, id)
		switch {
		case errors.Is(err, workflow.ErrScheduleBusy):
			return 0, "", wire.Errorf(api.ErrBusy, "%v", err)
		case errors.Is(err, workflow.ErrScheduleNotFound):
			return 0, "", wire.Errorf(api.ErrNotFound, "%v", err)
		}
		return run.ID, "", err
	}
	claim, err := c.Store.ClaimSchedule(ctx, id, time.Now())
	switch {
	case errors.Is(err, workflow.ErrScheduleNotFound):
		return 0, "", wire.Errorf(api.ErrNotFound, "%v", err)
	case err != nil:
		return 0, "", err
	case claim.Claimed && claim.Run != nil:
		return claim.Run.ID, "", nil
	}
	return 0, claim.Skipped, nil
}

// Pause writes paused on a run being driven or waiting at a gate.
func (c Control) Pause(ctx context.Context, id int64) error {
	run, err := c.live(ctx, id)
	if err != nil {
		return err
	}
	switch run.State {
	case workflow.RunRunning, workflow.RunWaitingReview:
		return c.Store.SetRunState(ctx, id, workflow.RunPaused)
	case workflow.RunPaused:
		return nil
	}
	return wire.Errorf(api.ErrInvalid, "run %d has not been claimed by a runner yet", id)
}

// Cancel ends a run as cancelled.
func (c Control) Cancel(ctx context.Context, id int64) error {
	run, err := c.live(ctx, id)
	if err != nil {
		return err
	}
	if err := c.Store.SetRunState(ctx, id, workflow.RunCancelled); err != nil {
		return err
	}
	// A paused step keeps its session, which nothing else would end.
	if run.CurrentStepRunID == nil {
		return nil
	}
	sessions, err := c.Store.StepRunSessions(ctx, *run.CurrentStepRunID)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if s.Agent != "" && s.Status != task.SessionEnded {
			if err := c.Store.EndSession(ctx, s.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// restart clears the current step's session, when it is unfinished, so the
// step is started over.
func (c Control) restart(ctx context.Context, run workflow.Run) error {
	if run.CurrentStepRunID == nil {
		return nil
	}
	sr, err := c.Store.GetStepRun(ctx, *run.CurrentStepRunID)
	if err != nil || sr.Finished() {
		return err
	}
	return runner.RestartStep(ctx, c.Store, sr.ID)
}

// Resume hands a paused run, or one nothing is driving, back to the
// supervisor.
func (c Control) Resume(ctx context.Context, id int64, startOver bool) error {
	run, err := c.run(ctx, id)
	if err != nil {
		return err
	}
	switch {
	case run.State.Terminal():
		return wire.Errorf(api.ErrEnded, "run %d is %s: %v", id, run.State, workflow.ErrRunEnded)
	case run.State != workflow.RunPaused && run.State != workflow.RunPending && c.driving(id):
		return wire.Errorf(api.ErrBusy, "run %d: %v", id, runner.ErrRunnerAlive)
	}
	if err := c.tmuxBusy(run); err != nil {
		return err
	}
	if startOver {
		if err := c.restart(ctx, run); err != nil {
			return err
		}
	}
	return c.Store.QueueRun(ctx, id)
}

// Retry re-enters a failed run at the step that failed, as runner.Retry
// did: continuing its session, or with fresh starting it over.
func (c Control) Retry(ctx context.Context, id int64, fresh bool) error {
	run, err := c.run(ctx, id)
	if err != nil {
		return err
	}
	if run.State != workflow.RunFailed {
		return wire.Errorf(api.ErrInvalid, "run %d is %s: %v", id, run.State, workflow.ErrRunNotFailed)
	}
	if err := c.tmuxBusy(run); err != nil {
		return err
	}
	if fresh {
		if err := c.restart(ctx, run); err != nil {
			return err
		}
	}
	if err := c.Store.RetryRun(ctx, id); err != nil {
		return err
	}
	return c.Store.QueueRun(ctx, id)
}

// route checks outcome against the step's edges. A step with none ends the
// run on any outcome.
func (c Control) route(ctx context.Context, runID int64, st workflow.Step, outcome string) (string, error) {
	o, err := workflow.NormalizeOutcome(outcome)
	if err != nil {
		return "", wire.Errorf(api.ErrInvalid, "%v", err)
	}
	edges, err := c.Store.OutgoingEdges(ctx, st.ID)
	if err != nil {
		return "", err
	}
	outcomes := make([]string, 0, len(edges))
	for _, e := range edges {
		outcomes = append(outcomes, e.Outcome)
	}
	if len(outcomes) > 0 && !slices.Contains(outcomes, o) {
		return "", wire.Errorf(api.ErrInvalid, "run %d: %s routes %s, not %s", runID, st.Name,
			strings.Join(outcomes, ", "), o)
	}
	return o, nil
}

// FinishStep hands off the current agent step of a run by hand, after a
// takeover, and sends a paused run on its way.
func (c Control) FinishStep(ctx context.Context, id int64, outcome, deliverable string) error {
	run, err := c.live(ctx, id)
	if err != nil {
		return err
	}
	if run.CurrentStepRunID == nil {
		return wire.Errorf(api.ErrInvalid, "run %d has no current step", id)
	}
	sr, err := c.Store.GetStepRun(ctx, *run.CurrentStepRunID)
	if err != nil {
		return err
	}
	st, err := c.Store.GetStep(ctx, sr.StepID)
	if err != nil {
		return err
	}
	switch {
	case st.Kind == workflow.StepGate:
		return wire.Errorf(api.ErrInvalid, "run %d: %s is a gate; answer its approval instead", id, st.Name)
	case sr.Finished():
		return wire.Errorf(api.ErrInvalid, "run %d: %s has already handed off: %s", id, st.Name, sr.Outcome)
	case run.State == workflow.RunRunning && c.driving(id):
		return wire.Errorf(api.ErrBusy, "run %d: %v; pause it first", id, runner.ErrRunnerAlive)
	}
	if err := c.tmuxBusy(run); err != nil {
		return err
	}
	o, err := c.route(ctx, id, st, outcome)
	if err != nil {
		return err
	}
	if err := c.Store.FinishStepRun(ctx, sr.ID, o, deliverable); err != nil {
		return err
	}
	return c.Store.QueueRun(ctx, id)
}

// Answer decides a gate. The first answer wins: any later one is refused
// with already_answered carrying it. device is "" for the local machine.
func (c Control) Answer(ctx context.Context, approvalID int64, option, message, device string) error {
	a, err := c.Store.GetApproval(ctx, approvalID)
	if errors.Is(err, workflow.ErrApprovalNotFound) {
		return wire.Errorf(api.ErrNotFound, "%v", err)
	}
	if err != nil {
		return err
	}
	if a.AnsweredAt != nil {
		return alreadyAnswered(a)
	}
	run, err := c.live(ctx, a.RunID)
	if err != nil {
		return err
	}
	if run.State != workflow.RunWaitingReview || run.CurrentStepRunID == nil || *run.CurrentStepRunID != a.StepRunID {
		return wire.Errorf(api.ErrInvalid, "run %d is %s, not waiting for review", run.ID, run.State)
	}
	sr, err := c.Store.GetStepRun(ctx, a.StepRunID)
	if err != nil {
		return err
	}
	st, err := c.Store.GetStep(ctx, sr.StepID)
	if err != nil {
		return err
	}
	o, err := c.route(ctx, run.ID, st, option)
	if err != nil {
		return err
	}
	// The step run is the decision; the database marks the approval.
	if err := c.Store.FinishStepRun(ctx, sr.ID, o, message); err != nil {
		return err
	}
	if device == "" {
		return nil
	}
	return c.Store.SetApprovalDevice(ctx, a.ID, device)
}

func alreadyAnswered(a workflow.Approval) error {
	e := wire.Errorf(api.ErrAlreadyAnswered, "run %d: %s already decided: %s", a.RunID, a.Title, a.Outcome)
	e.Data.Answer = answerRecord(a)
	return e
}

// gateOptions is the outcomes a gate's edges route; approve and reject for
// a gate with none.
func gateOptions(edges []workflow.Edge) []api.ApprovalOption {
	outcomes := make([]string, 0, len(edges))
	for _, e := range edges {
		outcomes = append(outcomes, e.Outcome)
	}
	if len(outcomes) == 0 {
		outcomes = []string{workflow.OutcomeApprove, workflow.OutcomeReject}
	}
	out := make([]api.ApprovalOption, len(outcomes))
	for i, o := range outcomes {
		out[i] = api.ApprovalOption{ID: o, Label: o}
	}
	return out
}

func idText(id int64) string { return fmt.Sprintf("%d", id) }
