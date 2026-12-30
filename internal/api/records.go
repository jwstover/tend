package api

import (
	"encoding/json"
	"time"
)

// Caller is where a connection or a change comes from.
type Caller string

// The callers.
const (
	CallerLocal  Caller = "local"
	CallerDevice Caller = "device"
)

// Values lists the callers for the schema.
func (Caller) Values() []string { return values(CallerLocal, CallerDevice) }

// Actor is who did something: the local machine, or a paired device.
type Actor struct {
	Caller   Caller   `json:"caller"`
	DeviceID DeviceID `json:"device_id,omitempty"`
}

// Status is what the daemon last saw an agent doing.
type Status string

// The statuses.
const (
	StatusStarting Status = "starting"
	StatusWorking  Status = "working"
	StatusIdle     Status = "idle"
	StatusBlocked  Status = "blocked"
	StatusEnded    Status = "ended"
)

// Values lists the statuses for the schema.
func (Status) Values() []string {
	return values(StatusStarting, StatusWorking, StatusIdle, StatusBlocked, StatusEnded)
}

// Capability is something a session supports right now.
type Capability string

// The capabilities.
const (
	CanPrompt    Capability = "prompt"
	CanInterrupt Capability = "interrupt"
	CanResume    Capability = "resume"
)

// Values lists the capabilities for the schema.
func (Capability) Values() []string { return values(CanPrompt, CanInterrupt, CanResume) }

// Session is an agent run over ACP, with no screen of its own. One hosted
// by another program has Host set and an empty Can.
type Session struct {
	ID         SessionID `json:"id"`
	TaskID     TaskID    `json:"task_id"`
	TaskNumber int64     `json:"task_number"`
	StepRunID  StepRunID `json:"step_run_id,omitempty"`
	Host       string    `json:"host,omitempty"`
	Agent      string    `json:"agent"`
	// AgentSessionID is the agent's own id, used to resume.
	AgentSessionID string       `json:"agent_session_id,omitempty"`
	Status         Status       `json:"status"`
	Cwd            string       `json:"cwd"`
	Label          string       `json:"label"`
	Model          string       `json:"model,omitempty"`
	Mode           string       `json:"mode,omitempty"`
	StartedAt      time.Time    `json:"started_at"`
	LastActiveAt   time.Time    `json:"last_active_at"`
	StartedBy      Actor        `json:"started_by"`
	Can            []Capability `json:"can"`
	// Error is why the session last stopped, when nobody asked it to.
	Error string `json:"error,omitempty"`
}

// TerminalSize is a terminal's size in cells.
type TerminalSize struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// Terminal is a pane running any program, including an agent. Local only.
type Terminal struct {
	ID         TerminalID   `json:"id"`
	TaskID     TaskID       `json:"task_id,omitempty"`
	TaskNumber int64        `json:"task_number,omitempty"`
	Command    []string     `json:"command"`
	Cwd        string       `json:"cwd"`
	Title      string       `json:"title"`
	Size       TerminalSize `json:"size"`
	// Agent and Status are set when an agent runs in it and reports.
	Agent     string     `json:"agent,omitempty"`
	Status    Status     `json:"status,omitempty"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	ExitCode  *int       `json:"exit_code,omitempty"`
}

// RunState is where a workflow run is in its life.
type RunState string

// The run states.
const (
	RunPending       RunState = "pending"
	RunRunning       RunState = "running"
	RunWaitingReview RunState = "waiting_review"
	RunPaused        RunState = "paused"
	RunDone          RunState = "done"
	RunFailed        RunState = "failed"
	RunCancelled     RunState = "cancelled"
)

// Values lists the run states for the schema.
func (RunState) Values() []string {
	return values(RunPending, RunRunning, RunWaitingReview, RunPaused, RunDone, RunFailed, RunCancelled)
}

// StepKind says whether a step runs an agent or waits for a decision.
type StepKind string

// The step kinds.
const (
	StepAgent StepKind = "agent"
	StepGate  StepKind = "gate"
)

// Values lists the step kinds for the schema.
func (StepKind) Values() []string { return values(StepAgent, StepGate) }

// Run is one execution of a workflow against a task.
type Run struct {
	ID               RunID      `json:"id"`
	WorkflowID       WorkflowID `json:"workflow_id"`
	WorkflowName     string     `json:"workflow_name"`
	TaskID           TaskID     `json:"task_id"`
	TaskNumber       int64      `json:"task_number"`
	Cwd              string     `json:"cwd"`
	State            RunState   `json:"state"`
	CurrentStepRunID StepRunID  `json:"current_step_run_id,omitempty"`
	CurrentStepName  string     `json:"current_step_name,omitempty"`
	CurrentStep      *StepRun   `json:"current_step,omitempty"`
	// Driving reports that the daemon is working on the run: while it is, a
	// step's process may be running, even if the run already says paused.
	Driving bool `json:"driving,omitempty"`
	// Error is why the run failed, or why a retried run is paused.
	Error      string     `json:"error,omitempty"`
	ScheduleID ScheduleID `json:"schedule_id,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
}

// StepRun is one execution of one step within a run.
type StepRun struct {
	ID             StepRunID  `json:"id"`
	RunID          RunID      `json:"run_id"`
	StepID         StepID     `json:"step_id"`
	StepName       string     `json:"step_name"`
	StepKind       StepKind   `json:"step_kind"`
	Iteration      int64      `json:"iteration"`
	Agent          string     `json:"agent,omitempty"`
	AgentSessionID string     `json:"agent_session_id,omitempty"`
	PromptRendered string     `json:"prompt_rendered,omitempty"`
	SystemPrompt   string     `json:"system_prompt,omitempty"`
	Model          string     `json:"model,omitempty"`
	PermissionMode string     `json:"permission_mode,omitempty"`
	AdvisorModel   string     `json:"advisor_model,omitempty"`
	Input          string     `json:"input,omitempty"`
	Feedback       string     `json:"feedback,omitempty"`
	Outcome        string     `json:"outcome,omitempty"`
	Deliverable    string     `json:"deliverable,omitempty"`
	LogPath        string     `json:"log_path,omitempty"`
	StartedAt      time.Time  `json:"started_at"`
	EndedAt        *time.Time `json:"ended_at,omitempty"`
}

// ApprovalKind is what is waiting to be decided.
type ApprovalKind string

// The approval kinds.
const (
	ApprovalGate       ApprovalKind = "gate"
	ApprovalPermission ApprovalKind = "permission"
)

// Values lists the approval kinds for the schema.
func (ApprovalKind) Values() []string { return values(ApprovalGate, ApprovalPermission) }

// ApprovalOption is one way to answer an approval.
type ApprovalOption struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	NeedsMessage bool   `json:"needs_message"`
}

// ApprovalAnswer is how an approval was answered.
type ApprovalAnswer struct {
	OptionID   string    `json:"option_id"`
	Message    string    `json:"message,omitempty"`
	By         Actor     `json:"by"`
	AnsweredAt time.Time `json:"answered_at"`
}

// Approval is a workflow gate or a tool permission, one shape for both.
type Approval struct {
	ID         ApprovalID   `json:"id"`
	Kind       ApprovalKind `json:"kind"`
	TaskID     TaskID       `json:"task_id"`
	TaskNumber int64        `json:"task_number"`
	RunID      RunID        `json:"run_id,omitempty"`
	SessionID  SessionID    `json:"session_id,omitempty"`
	Title      string       `json:"title"`
	// Detail is the gate's input, or the tool call.
	Detail    string           `json:"detail"`
	Options   []ApprovalOption `json:"options"`
	CreatedAt time.Time        `json:"created_at"`
	// Answer is absent while the approval is open.
	Answer *ApprovalAnswer `json:"answer,omitempty"`
}

// TranscriptKind is what one transcript item is.
type TranscriptKind string

// The transcript item kinds. Anything a translator doesn't recognise is
// kept as other, with the original in Data.
const (
	TranscriptUserMessage TranscriptKind = "user_message"
	TranscriptAgentText   TranscriptKind = "agent_text"
	TranscriptThinking    TranscriptKind = "thinking"
	TranscriptToolCall    TranscriptKind = "tool_call"
	TranscriptToolResult  TranscriptKind = "tool_result"
	TranscriptPlan        TranscriptKind = "plan"
	TranscriptUsage       TranscriptKind = "usage"
	TranscriptOther       TranscriptKind = "other"
)

// Values lists the transcript item kinds for the schema.
func (TranscriptKind) Values() []string {
	return values(TranscriptUserMessage, TranscriptAgentText, TranscriptThinking, TranscriptToolCall,
		TranscriptToolResult, TranscriptPlan, TranscriptUsage, TranscriptOther)
}

// TranscriptItem is one line of a saved transcript, the same for every
// agent. A later item with the same ID replaces the earlier one. Saved
// transcripts outlive releases, so it follows the API's "only add" rule.
type TranscriptItem struct {
	ID   string         `json:"id"`
	Kind TranscriptKind `json:"kind"`
	At   time.Time      `json:"at"`
	// From is who sent a user message.
	From       *Actor          `json:"from,omitempty"`
	Text       string          `json:"text,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolName   string          `json:"tool_name,omitempty"`
	Input      json.RawMessage `json:"input,omitempty"`
	Output     json.RawMessage `json:"output,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
	// Unsaved marks partial text sent live: it is not in the file and does
	// not count towards the byte offset.
	Unsaved bool `json:"unsaved,omitempty"`
}

// values renders an enum's constants as the schema lists them.
func values[T ~string](vs ...T) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = string(v)
	}
	return out
}
