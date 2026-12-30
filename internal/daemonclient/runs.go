package daemonclient

// The workflow methods as the TUI and CLI call them, with tend's own ids.

import (
	"context"
	"errors"
	"io"
	"strconv"
	"sync"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/wire"
)

// Runs changes workflow runs and follows their logs. It connects, starting
// the daemon if need be, on the first call that needs it, so making one
// costs nothing. It is safe for concurrent use.
type Runs struct {
	opts Options

	mu     sync.Mutex
	client *Client
}

// NewRuns makes a Runs for the daemon opts describe.
func NewRuns(opts Options) *Runs { return &Runs{opts: opts} }

func (r *Runs) dial(ctx context.Context) (*Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client != nil {
		return r.client, nil
	}
	c, err := Dial(ctx, r.opts)
	if err != nil {
		return nil, err
	}
	r.client = c
	return c, nil
}

// Close drops the connection, if one was made. The daemon keeps running.
func (r *Runs) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client == nil {
		return nil
	}
	err := r.client.Close()
	r.client = nil
	return err
}

// Ping makes sure a daemon is running, so that live runs are being driven.
func (r *Runs) Ping(ctx context.Context) error {
	c, err := r.dial(ctx)
	if err != nil {
		return err
	}
	_, err = c.Status(ctx)
	return err
}

// resends is how often a call is sent again over a new connection.
const resends = 3

// call sends one call, again if the connection drops under it. A change
// keeps its request_id, so the daemon makes it once.
func (r *Runs) call(ctx context.Context, method string, params, result any) error {
	c, err := r.dial(ctx)
	if err != nil {
		return err
	}
	for i := 0; ; i++ {
		err = c.Call(ctx, method, params, result)
		if i >= resends || !errors.Is(err, ErrDisconnected) || ctx.Err() != nil {
			return err
		}
	}
}

func runID(id int64) api.RunID { return api.RunID(strconv.FormatInt(id, 10)) }

func (r *Runs) start(ctx context.Context, p api.RunStartParams) (int64, string, error) {
	p.RequestID = NewRequestID()
	var res api.RunStartResult
	if err := r.call(ctx, api.MethodRunStart, p, &res); err != nil {
		return 0, "", err
	}
	if res.Run == nil {
		return 0, res.Skipped, nil
	}
	id, err := strconv.ParseInt(string(res.Run.ID), 10, 64)
	return id, "", err
}

// Start starts a workflow on a task and returns the run's id.
func (r *Runs) Start(ctx context.Context, workflowID, taskID int64, cwd string) (int64, error) {
	id, _, err := r.start(ctx, api.RunStartParams{
		WorkflowID: api.WorkflowID(strconv.FormatInt(workflowID, 10)),
		TaskID:     api.TaskID(strconv.FormatInt(taskID, 10)),
		Cwd:        cwd,
	})
	return id, err
}

// StartSchedule starts a run of a schedule: now, or with dueOnly by
// claiming its due time, where skipped says why nothing started. Both are
// zero when the schedule turned out not to be due.
func (r *Runs) StartSchedule(ctx context.Context, scheduleID int64, dueOnly bool) (id int64, skipped string, err error) {
	return r.start(ctx, api.RunStartParams{
		ScheduleID: api.ScheduleID(strconv.FormatInt(scheduleID, 10)), DueOnly: dueOnly,
	})
}

// Pause pauses a run.
func (r *Runs) Pause(ctx context.Context, id int64) error {
	return r.call(ctx, api.MethodRunPause, api.RunActionParams{RequestID: NewRequestID(), RunID: runID(id)}, nil)
}

// Cancel cancels a run.
func (r *Runs) Cancel(ctx context.Context, id int64) error {
	return r.call(ctx, api.MethodRunCancel, api.RunActionParams{RequestID: NewRequestID(), RunID: runID(id)}, nil)
}

// Resume sends a paused run on, with startOver running its step again.
func (r *Runs) Resume(ctx context.Context, id int64, startOver bool) error {
	return r.call(ctx, api.MethodRunResume,
		api.RunResumeParams{RequestID: NewRequestID(), RunID: runID(id), StartOver: startOver}, nil)
}

// Retry re-enters a failed run, with fresh on a new session.
func (r *Runs) Retry(ctx context.Context, id int64, fresh bool) error {
	return r.call(ctx, api.MethodRunRetry,
		api.RunRetryParams{RequestID: NewRequestID(), RunID: runID(id), Fresh: fresh}, nil)
}

// FinishStep hands off a run's current step by hand and sends the run on.
func (r *Runs) FinishStep(ctx context.Context, id int64, outcome, deliverable string) error {
	return r.call(ctx, api.MethodRunFinishStep, api.RunFinishStepParams{
		RequestID: NewRequestID(), RunID: runID(id), Outcome: outcome, Deliverable: deliverable,
	}, nil)
}

// Decide answers the gate a run is waiting at. A gate someone else answered
// first is refused with already_answered, naming the answer.
func (r *Runs) Decide(ctx context.Context, id int64, outcome, message string) error {
	var open api.ApprovalListResult
	if err := r.call(ctx, api.MethodApprovalList, api.ApprovalListParams{RunID: runID(id)}, &open); err != nil {
		return err
	}
	if len(open.Approvals) == 0 {
		return wire.Errorf(api.ErrInvalid, "run %d has no gate waiting to be decided", id)
	}
	return r.Answer(ctx, open.Approvals[0].ID, outcome, message)
}

// Answer answers one approval.
func (r *Runs) Answer(ctx context.Context, approval api.ApprovalID, option, message string) error {
	return r.call(ctx, api.MethodApprovalAnswer, api.ApprovalAnswerParams{
		RequestID: NewRequestID(), ApprovalID: approval, OptionID: option, Message: message,
	}, nil)
}

// Driving reports whether the daemon is still working on a run, so that a
// step's process may be running.
func (r *Runs) Driving(ctx context.Context, id int64) (bool, error) {
	var res api.RunGetResult
	if err := r.call(ctx, api.MethodRunGet, api.RunGetParams{RunID: runID(id)}, &res); err != nil {
		return false, err
	}
	return res.Run.Driving, nil
}

// StopSession ends a session the daemon runs, after its recap.
func (r *Runs) StopSession(ctx context.Context, id int64) error {
	return r.call(ctx, api.MethodSessionStop, api.SessionActionParams{
		RequestID: NewRequestID(), SessionID: api.SessionID(strconv.FormatInt(id, 10)),
	}, nil)
}

// FollowLog reads a step run's log from a byte offset as it is written,
// ending once nothing more will be. It outlasts lost connections.
func (r *Runs) FollowLog(ctx context.Context, id, stepRunID, offset int64) io.ReadCloser {
	c, err := r.dial(ctx)
	if err != nil {
		return io.NopCloser(errReader{err})
	}
	return c.Follow(ctx, api.MethodRunLog, offset, func(offset int64) any {
		return api.RunLogParams{
			RunID: runID(id), StepRunID: api.StepRunID(strconv.FormatInt(stepRunID, 10)), Offset: offset,
		}
	})
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
