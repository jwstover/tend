package api

import (
	"reflect"
	"time"
)

// Method names.
const (
	MethodHello           = "hello"
	MethodDaemonStatus    = "daemon.status"
	MethodDaemonRestart   = "daemon.restart"
	MethodDaemonStop      = "daemon.stop"
	MethodEventsSubscribe = "events.subscribe"
	MethodStreamCredit    = "stream.credit"
	MethodStreamClose     = "stream.close"
	MethodRunList         = "run.list"
	MethodRunGet          = "run.get"
	MethodRunStart        = "run.start"
	MethodRunPause        = "run.pause"
	MethodRunCancel       = "run.cancel"
	MethodRunResume       = "run.resume"
	MethodRunRetry        = "run.retry"
	MethodRunFinishStep   = "run.finish_step"
	MethodRunLog          = "run.log"
	MethodApprovalList    = "approval.list"
	MethodApprovalAnswer  = "approval.answer"
)

// Empty is the parameters or result of a method that has none.
type Empty struct{}

// HelloParams opens every connection.
type HelloParams struct {
	ClientVersion string `json:"client_version"`
	// APIVersions are the API versions the client speaks.
	APIVersions []int `json:"api_versions"`
	// SnapshotFormats are the terminal snapshot formats it can read.
	SnapshotFormats []string `json:"snapshot_formats,omitempty"`
}

// HelloResult is the daemon's answer to hello.
type HelloResult struct {
	DaemonVersion string `json:"daemon_version"`
	APIVersion    int    `json:"api_version"`
	// InstanceID is new on every start of the daemon.
	InstanceID string `json:"instance_id"`
	Caller     Caller `json:"caller"`
}

// DaemonStatusResult describes the running daemon.
type DaemonStatusResult struct {
	DaemonVersion string    `json:"daemon_version"`
	APIVersions   []int     `json:"api_versions"`
	InstanceID    string    `json:"instance_id"`
	StartedAt     time.Time `json:"started_at"`
	LiveRuns      int       `json:"live_runs"`
}

// DaemonControlParams asks the daemon to restart or stop. Running agents
// are kept.
type DaemonControlParams struct {
	RequestID RequestID `json:"request_id"`
}

// StreamCreditParams lets the daemon send Bytes more on a stream.
type StreamCreditParams struct {
	Stream uint32 `json:"stream"`
	Bytes  int64  `json:"bytes"`
}

// StreamCloseParams closes a stream.
type StreamCloseParams struct {
	Stream uint32 `json:"stream"`
}

// StreamResult is what a method that opens a stream returns.
type StreamResult struct {
	Stream uint32 `json:"stream"`
}

// RunListParams narrows run.list; with nothing set it lists every run.
type RunListParams struct {
	TaskID TaskID `json:"task_id,omitempty"`
	// LiveOnly leaves out runs that have ended.
	LiveOnly bool `json:"live_only,omitempty"`
}

// RunListResult is the runs, newest first.
type RunListResult struct {
	Runs []Run `json:"runs"`
}

// RunGetParams names a run.
type RunGetParams struct {
	RunID RunID `json:"run_id"`
}

// RunGetResult is one run and its step runs, oldest first.
type RunGetResult struct {
	Run   Run       `json:"run"`
	Steps []StepRun `json:"steps"`
}

// RunStartParams starts a workflow on a task: either the three of
// workflow_id, task_id and cwd, or a schedule_id, which says all three.
type RunStartParams struct {
	RequestID  RequestID  `json:"request_id"`
	WorkflowID WorkflowID `json:"workflow_id,omitempty"`
	TaskID     TaskID     `json:"task_id,omitempty"`
	Cwd        string     `json:"cwd,omitempty"`
	// ScheduleID starts a run of a schedule.
	ScheduleID ScheduleID `json:"schedule_id,omitempty"`
	// DueOnly claims the schedule's due time: nothing starts unless it is
	// due, and its next time moves on. Without it the run starts now,
	// refused while the schedule's last run is live.
	DueOnly bool `json:"due_only,omitempty"`
}

// RunStartResult is the run that was started. A due schedule may start
// none, saying why in Skipped.
type RunStartResult struct {
	Run     *Run   `json:"run,omitempty"`
	Skipped string `json:"skipped,omitempty"`
}

// RunActionParams names the run that run.pause or run.cancel acts on.
type RunActionParams struct {
	RequestID RequestID `json:"request_id"`
	RunID     RunID     `json:"run_id"`
}

// RunResumeParams resumes a paused run.
type RunResumeParams struct {
	RequestID RequestID `json:"request_id"`
	RunID     RunID     `json:"run_id"`
	// StartOver runs the step again instead of continuing it.
	StartOver bool `json:"start_over,omitempty"`
}

// RunRetryParams re-enters a failed run at the step that failed.
type RunRetryParams struct {
	RequestID RequestID `json:"request_id"`
	RunID     RunID     `json:"run_id"`
	// Fresh starts the step over on a new session.
	Fresh bool `json:"fresh,omitempty"`
}

// RunFinishStepParams hands off the current step, after a takeover.
type RunFinishStepParams struct {
	RequestID   RequestID `json:"request_id"`
	RunID       RunID     `json:"run_id"`
	Outcome     string    `json:"outcome"`
	Deliverable string    `json:"deliverable,omitempty"`
}

// RunResult is the run as a change left it.
type RunResult struct {
	Run Run `json:"run"`
}

// RunLogParams opens a step's log.
type RunLogParams struct {
	RunID RunID `json:"run_id"`
	// StepRunID defaults to the run's current step.
	StepRunID StepRunID `json:"step_run_id,omitempty"`
	// Offset is the byte to start from.
	Offset int64 `json:"offset,omitempty"`
}

// ApprovalListParams narrows approval.list; with nothing set it lists the
// open approvals.
type ApprovalListParams struct {
	RunID RunID `json:"run_id,omitempty"`
}

// ApprovalListResult is the open approvals.
type ApprovalListResult struct {
	Approvals []Approval `json:"approvals"`
}

// ApprovalAnswerParams answers an approval. The first answer wins.
type ApprovalAnswerParams struct {
	RequestID  RequestID  `json:"request_id"`
	ApprovalID ApprovalID `json:"approval_id"`
	OptionID   string     `json:"option_id"`
	Message    string     `json:"message,omitempty"`
}

// ApprovalAnswerResult is the approval with its answer.
type ApprovalAnswerResult struct {
	Approval Approval `json:"approval"`
}

// Method describes one method: its name, who may call it and the types of
// its parameters and result.
type Method struct {
	Name    string
	Access  Access
	Summary string
	Params  reflect.Type
	Result  reflect.Type
}

func method[P, R any](name string, access Access, summary string) Method {
	return Method{
		Name: name, Access: access, Summary: summary,
		Params: reflect.TypeFor[P](), Result: reflect.TypeFor[R](),
	}
}

// Methods returns every method. This is the one place a method's access is
// set, for the daemon to check before any method runs.
func Methods() []Method {
	return []Method{
		method[HelloParams, HelloResult](MethodHello, AccessOpen, "The first call on a connection."),
		method[Empty, DaemonStatusResult](MethodDaemonStatus, AccessOpen, "Describe the running daemon."),
		method[DaemonControlParams, Empty](MethodDaemonRestart, AccessLocal, "Restart the daemon, keeping running agents."),
		method[DaemonControlParams, Empty](MethodDaemonStop, AccessLocal, "Stop the daemon, keeping running agents."),
		method[Empty, Empty](MethodEventsSubscribe, AccessOpen, "Get a snapshot, then changes."),
		method[StreamCreditParams, Empty](MethodStreamCredit, AccessOpen, "Allow more bytes on a stream."),
		method[StreamCloseParams, Empty](MethodStreamClose, AccessOpen, "Close a stream."),
		method[RunListParams, RunListResult](MethodRunList, AccessOpen, "List runs."),
		method[RunGetParams, RunGetResult](MethodRunGet, AccessOpen, "Get a run and its steps."),
		method[RunStartParams, RunStartResult](MethodRunStart, AccessOpen, "Start a workflow on a task."),
		method[RunActionParams, RunResult](MethodRunPause, AccessOpen, "Pause a run."),
		method[RunActionParams, RunResult](MethodRunCancel, AccessOpen, "Cancel a run."),
		method[RunResumeParams, RunResult](MethodRunResume, AccessOpen, "Resume a paused run."),
		method[RunRetryParams, RunResult](MethodRunRetry, AccessOpen, "Retry a failed run."),
		method[RunFinishStepParams, RunResult](MethodRunFinishStep, AccessOpen, "Hand off the current step."),
		method[RunLogParams, StreamResult](MethodRunLog, AccessOpen, "Stream a step's log."),
		method[ApprovalListParams, ApprovalListResult](MethodApprovalList, AccessOpen, "List open approvals."),
		method[ApprovalAnswerParams, ApprovalAnswerResult](MethodApprovalAnswer, AccessOpen, "Answer an approval."),
	}
}
