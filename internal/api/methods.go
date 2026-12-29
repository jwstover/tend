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

	MethodSessionList      = "session.list"
	MethodSessionGet       = "session.get"
	MethodSessionStart     = "session.start"
	MethodSessionPrompt    = "session.prompt"
	MethodSessionInterrupt = "session.interrupt"
	MethodSessionStop      = "session.stop"
	// MethodSessionStopBackground stops the commands an agent left running.
	MethodSessionStopBackground = "session.stop_background"
	MethodSessionResume         = "session.resume"
	MethodSessionSetOptions     = "session.set_options"
	MethodSessionTranscript     = "session.transcript"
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
	// SessionID lists only that session's permission requests.
	SessionID SessionID `json:"session_id,omitempty"`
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

// SessionListParams narrows session.list; with nothing set it lists every
// session.
type SessionListParams struct {
	TaskID TaskID `json:"task_id,omitempty"`
	// LiveOnly leaves out sessions that have ended.
	LiveOnly bool `json:"live_only,omitempty"`
}

// SessionListResult is the sessions, most recently active first.
type SessionListResult struct {
	Sessions []Session `json:"sessions"`
}

// SessionGetParams names a session.
type SessionGetParams struct {
	SessionID SessionID `json:"session_id"`
}

// SessionStartParams starts an agent on a task.
type SessionStartParams struct {
	RequestID RequestID `json:"request_id"`
	TaskID    TaskID    `json:"task_id"`
	// Agent is the agent's name, claude or codex.
	Agent string `json:"agent"`
	// Cwd defaults to where the task was last worked on, else its
	// project's directory.
	Cwd string `json:"cwd,omitempty"`
	// Model and Mode are the agent's own ids. Unset, the agent's default
	// model and the mode that asks first are used.
	Model string `json:"model,omitempty"`
	Mode  string `json:"mode,omitempty"`
	// Prompt is sent once the agent is ready.
	Prompt string `json:"prompt,omitempty"`
}

// SessionActionParams names the session that session.interrupt,
// session.stop, session.stop_background or session.resume acts on.
type SessionActionParams struct {
	RequestID RequestID `json:"request_id"`
	SessionID SessionID `json:"session_id"`
}

// SessionPromptParams sends a prompt. A session closed while idle is
// resumed first; one still on its last prompt refuses with busy.
type SessionPromptParams struct {
	RequestID RequestID `json:"request_id"`
	SessionID SessionID `json:"session_id"`
	Text      string    `json:"text"`
}

// SessionSetOptionsParams changes a session's model or mode.
type SessionSetOptionsParams struct {
	RequestID RequestID `json:"request_id"`
	SessionID SessionID `json:"session_id"`
	Model     string    `json:"model,omitempty"`
	Mode      string    `json:"mode,omitempty"`
}

// SessionResult is a session: for a change, as it was left.
type SessionResult struct {
	Session Session `json:"session"`
}

// SessionTranscriptParams opens a session's transcript.
type SessionTranscriptParams struct {
	SessionID SessionID `json:"session_id"`
	// Offset is the byte of the saved transcript to start from. Unsaved
	// items are not part of it.
	Offset int64 `json:"offset,omitempty"`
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
		method[SessionListParams, SessionListResult](MethodSessionList, AccessOpen, "List sessions."),
		method[SessionGetParams, SessionResult](MethodSessionGet, AccessOpen, "Get a session."),
		method[SessionStartParams, SessionResult](MethodSessionStart, AccessOpen, "Start an agent on a task."),
		method[SessionPromptParams, SessionResult](MethodSessionPrompt, AccessOpen, "Send a prompt."),
		method[SessionActionParams, SessionResult](MethodSessionInterrupt, AccessOpen, "Interrupt the turn under way."),
		method[SessionActionParams, SessionResult](MethodSessionStop, AccessOpen, "End a session."),
		method[SessionActionParams, SessionResult](MethodSessionStopBackground, AccessOpen, "Stop what the agent left running."),
		method[SessionActionParams, SessionResult](MethodSessionResume, AccessOpen, "Start an ended session again."),
		method[SessionSetOptionsParams, SessionResult](MethodSessionSetOptions, AccessOpen, "Change the model or mode."),
		method[SessionTranscriptParams, StreamResult](MethodSessionTranscript, AccessOpen, "Stream a session's transcript."),
	}
}
