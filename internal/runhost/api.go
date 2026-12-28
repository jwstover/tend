package runhost

// The run.* and approval.* methods.

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemon"
	"github.com/jwstover/tend/internal/request"
	"github.com/jwstover/tend/internal/wire"
	"github.com/jwstover/tend/internal/workflow"
)

// txStore is what an action writes through: the store bound to the
// request's transaction.
type txStore interface {
	ControlStore
	recordStore
}

// Options adds the host to a daemon's options.
func (h *Host) Options(o daemon.Options) daemon.Options {
	o.Actions, o.Handlers, o.Snapshot, o.Work = h.Actions(), h.Handlers(), h.Snapshot, h.Work
	return o
}

func decode[P any](raw json.RawMessage) (P, error) {
	var p P
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, &wire.Error{Code: wire.CodeInvalidParams, Message: "bad parameters: " + err.Error()}
	}
	return p, nil
}

// id reads an id the daemon once handed out.
func id[T ~string](what string, v T) (int64, error) {
	n, err := strconv.ParseInt(string(v), 10, 64)
	if err != nil || n <= 0 {
		return 0, wire.Errorf(api.ErrNotFound, "no %s %q", what, string(v))
	}
	return n, nil
}

// optionalID is id for a parameter that may be absent, which is 0.
func optionalID[T ~string](what string, v T) (int64, error) {
	if v == "" {
		return 0, nil
	}
	return id(what, v)
}

// action is a Write action whose parameters are a P.
func action[P any](h *Host, do func(ctx context.Context, c Control, s txStore, req daemon.Request, p P) (any, error)) daemon.Action {
	return daemon.Action{Write: func(ctx context.Context, tx request.Tx, req daemon.Request) (any, error) {
		s, ok := tx.(txStore)
		if !ok {
			return nil, errors.New("the database cannot change runs")
		}
		p, err := decode[P](req.Params)
		if err != nil {
			return nil, err
		}
		return do(ctx, Control{Store: s, Driving: h.driving, TmuxRunner: h.tmux}, s, req, p)
	}}
}

// onRun is an action that changes one run and answers with it.
func onRun[P any](h *Host, runOf func(P) api.RunID, do func(ctx context.Context, c Control, runID int64, p P) error) daemon.Action {
	return action(h, func(ctx context.Context, c Control, s txStore, _ daemon.Request, p P) (any, error) {
		runID, err := id("run", runOf(p))
		if err != nil {
			return nil, err
		}
		if err := do(ctx, c, runID, p); err != nil {
			return nil, err
		}
		rec, err := h.record(ctx, s, runID)
		return api.RunResult{Run: rec}, err
	})
}

func (h *Host) record(ctx context.Context, s txStore, runID int64) (api.Run, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return api.Run{}, err
	}
	return runRecord(ctx, s, run, h.driving(runID))
}

// Actions are the methods that change something.
func (h *Host) Actions() map[string]daemon.Action {
	return map[string]daemon.Action{
		api.MethodRunStart: action(h, func(ctx context.Context, c Control, s txStore, _ daemon.Request, p api.RunStartParams) (any, error) {
			var runID int64
			var skipped string
			scheduleID, err := optionalID("schedule", p.ScheduleID)
			if err != nil {
				return nil, err
			}
			if scheduleID != 0 {
				runID, skipped, err = c.StartSchedule(ctx, scheduleID, p.DueOnly)
			} else {
				var workflowID, taskID int64
				if workflowID, err = id("workflow", p.WorkflowID); err == nil {
					if taskID, err = id("task", p.TaskID); err == nil {
						runID, err = c.Start(ctx, workflowID, taskID, p.Cwd)
					}
				}
			}
			if err != nil {
				return nil, err
			}
			if runID == 0 {
				return api.RunStartResult{Skipped: skipped}, nil
			}
			rec, err := h.record(ctx, s, runID)
			return api.RunStartResult{Run: &rec}, err
		}),
		api.MethodRunPause: onRun(h, func(p api.RunActionParams) api.RunID { return p.RunID },
			func(ctx context.Context, c Control, runID int64, _ api.RunActionParams) error {
				return c.Pause(ctx, runID)
			}),
		api.MethodRunCancel: onRun(h, func(p api.RunActionParams) api.RunID { return p.RunID },
			func(ctx context.Context, c Control, runID int64, _ api.RunActionParams) error {
				return c.Cancel(ctx, runID)
			}),
		api.MethodRunResume: onRun(h, func(p api.RunResumeParams) api.RunID { return p.RunID },
			func(ctx context.Context, c Control, runID int64, p api.RunResumeParams) error {
				return c.Resume(ctx, runID, p.StartOver)
			}),
		api.MethodRunRetry: onRun(h, func(p api.RunRetryParams) api.RunID { return p.RunID },
			func(ctx context.Context, c Control, runID int64, p api.RunRetryParams) error {
				return c.Retry(ctx, runID, p.Fresh)
			}),
		api.MethodRunFinishStep: onRun(h, func(p api.RunFinishStepParams) api.RunID { return p.RunID },
			func(ctx context.Context, c Control, runID int64, p api.RunFinishStepParams) error {
				return c.FinishStep(ctx, runID, p.Outcome, p.Deliverable)
			}),
		api.MethodApprovalAnswer: action(h, func(ctx context.Context, c Control, s txStore, req daemon.Request, p api.ApprovalAnswerParams) (any, error) {
			approvalID, err := id("approval", p.ApprovalID)
			if err != nil {
				return nil, err
			}
			if err := c.Answer(ctx, approvalID, p.OptionID, p.Message, string(req.DeviceID)); err != nil {
				return nil, err
			}
			a, err := s.GetApproval(ctx, approvalID)
			if err != nil {
				return nil, err
			}
			rec, err := approvalRecord(ctx, s, a)
			return api.ApprovalAnswerResult{Approval: rec}, err
		}),
	}
}

// Handlers are the methods that only read.
func (h *Host) Handlers() map[string]daemon.Handler {
	return map[string]daemon.Handler{
		api.MethodRunList:      h.runList,
		api.MethodRunGet:       h.runGet,
		api.MethodRunLog:       h.runLogStream,
		api.MethodApprovalList: h.approvalList,
	}
}

func (h *Host) runList(ctx context.Context, call *daemon.Call) (any, error) {
	p, err := decode[api.RunListParams](call.Params)
	if err != nil {
		return nil, err
	}
	taskID, err := optionalID("task", p.TaskID)
	if err != nil {
		return nil, err
	}
	var runs []workflow.Run
	switch {
	case taskID != 0:
		runs, err = h.store.ListRunsForTask(ctx, taskID)
	case p.LiveOnly:
		runs, err = h.store.ListActiveRuns(ctx)
	default:
		runs, err = h.store.ListRuns(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := api.RunListResult{Runs: []api.Run{}}
	for _, run := range runs {
		if p.LiveOnly && run.State.Terminal() {
			continue
		}
		rec, err := runRecord(ctx, h.store, run, h.driving(run.ID))
		if err != nil {
			return nil, err
		}
		out.Runs = append(out.Runs, rec)
	}
	return out, nil
}

func (h *Host) loadRun(ctx context.Context, runID api.RunID) (workflow.Run, error) {
	n, err := id("run", runID)
	if err != nil {
		return workflow.Run{}, err
	}
	return Control{Store: h.store}.run(ctx, n)
}

func (h *Host) runGet(ctx context.Context, call *daemon.Call) (any, error) {
	p, err := decode[api.RunGetParams](call.Params)
	if err != nil {
		return nil, err
	}
	run, err := h.loadRun(ctx, p.RunID)
	if err != nil {
		return nil, err
	}
	// Asked first: a run that is not driven now has stopped writing.
	driving := h.driving(run.ID)
	rec, err := runRecord(ctx, h.store, run, driving)
	if err != nil {
		return nil, err
	}
	stepRuns, err := h.store.ListStepRunsForRun(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	out := api.RunGetResult{Run: rec, Steps: []api.StepRun{}}
	for _, sr := range stepRuns {
		step, err := stepRecord(ctx, h.store, sr)
		if err != nil {
			return nil, err
		}
		out.Steps = append(out.Steps, step)
	}
	return out, nil
}

func (h *Host) approvalList(ctx context.Context, call *daemon.Call) (any, error) {
	p, err := decode[api.ApprovalListParams](call.Params)
	if err != nil {
		return nil, err
	}
	runID, err := optionalID("run", p.RunID)
	if err != nil {
		return nil, err
	}
	approvals, err := h.approvals(ctx, runID)
	if err != nil {
		return nil, err
	}
	return api.ApprovalListResult{Approvals: approvals}, nil
}

func (h *Host) approvals(ctx context.Context, runID int64) ([]api.Approval, error) {
	open, err := h.store.OpenApprovals(ctx, runID)
	if err != nil {
		return nil, err
	}
	out := []api.Approval{}
	for _, a := range open {
		rec, err := approvalRecord(ctx, h.store, a)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// Snapshot is the live runs and open approvals.
func (h *Host) Snapshot(ctx context.Context) (api.SnapshotEvent, error) {
	var snap api.SnapshotEvent
	runs, err := h.store.ListActiveRuns(ctx)
	if err != nil {
		return snap, err
	}
	for _, run := range runs {
		rec, err := runRecord(ctx, h.store, run, h.driving(run.ID))
		if err != nil {
			return snap, err
		}
		snap.Runs = append(snap.Runs, rec)
	}
	snap.Approvals, err = h.approvals(ctx, 0)
	return snap, err
}

// logCheckEvery is how stale a log stream's idea of "more is coming" may
// be. The daemon asks far more often than that.
const logCheckEvery = 250 * time.Millisecond

func (h *Host) runLogStream(ctx context.Context, call *daemon.Call) (any, error) {
	p, err := decode[api.RunLogParams](call.Params)
	if err != nil {
		return nil, err
	}
	run, err := h.loadRun(ctx, p.RunID)
	if err != nil {
		return nil, err
	}
	stepRunID, err := optionalID("step run", p.StepRunID)
	if err != nil {
		return nil, err
	}
	if stepRunID == 0 && run.CurrentStepRunID != nil {
		stepRunID = *run.CurrentStepRunID
	}
	if stepRunID == 0 {
		return nil, wire.Errorf(api.ErrNotFound, "run %d has no step runs yet", run.ID)
	}
	sr, err := h.store.GetStepRun(ctx, stepRunID)
	if errors.Is(err, workflow.ErrStepRunNotFound) || err == nil && sr.RunID != run.ID {
		return nil, wire.Errorf(api.ErrNotFound, "run %d has no step run %d", run.ID, stepRunID)
	}
	if err != nil {
		return nil, err
	}
	st, err := h.store.GetStep(ctx, sr.StepID)
	if err != nil {
		return nil, err
	}
	if st.Kind == workflow.StepGate {
		return nil, wire.Errorf(api.ErrInvalid, "%s is a gate; it has no log", st.Name)
	}
	path := sr.LogPath
	if path == "" {
		if path, err = agent.StepLogPath(run.ID, sr.ID); err != nil {
			return nil, err
		}
	}
	// The log is complete once no process writes it and either the step has
	// handed off or the run is over.
	var checked time.Time
	over := false
	done := func() bool {
		if h.executing(sr.ID) {
			return false
		}
		if over || time.Since(checked) < logCheckEvery {
			return over
		}
		checked = time.Now()
		cur, err := h.store.GetStepRun(context.WithoutCancel(ctx), sr.ID)
		if err != nil {
			return errors.Is(err, workflow.ErrStepRunNotFound)
		}
		if over = cur.Finished(); !over {
			r, err := h.store.GetRun(context.WithoutCancel(ctx), run.ID)
			over = err == nil && r.State.Terminal()
		}
		return over
	}
	return call.OpenStream(path, p.Offset, done)
}
