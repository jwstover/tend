package task

import (
	"errors"
	"time"
)

// ErrSessionNotFound is returned when no session has the given id.
var ErrSessionNotFound = errors.New("session not found")

// ErrPromptBusy is a prompt for a session that has one unfinished.
var ErrPromptBusy = errors.New("the session is still working on the last prompt")

// ErrPermissionNotFound is returned when no permission request has the
// given id.
var ErrPermissionNotFound = errors.New("permission request not found")

// ErrSessionChanged is a write refused because the session's agent was
// closed or replaced meanwhile.
var ErrSessionChanged = errors.New("the session changed meanwhile")

// SessionStatus is what tend last observed about a Claude Code session's
// own state. It is a cache of something watched from outside the
// process, not a workflow the user moves a row through — which is why
// it's a plain string column with no states-table foreign key the way
// Task.State has. A value tend doesn't recognize reads as SessionUnknown
// rather than failing.
type SessionStatus string

const (
	// SessionUnknown is the honest default for a session tend has never
	// heard from: a row from before launch-time rows existed, or a
	// status value tend doesn't recognize. A session tend launched
	// itself never starts here — it starts at SessionStarting.
	SessionUnknown SessionStatus = "unknown"
	// SessionStarting means claude is being started, or is up, but
	// nothing has been observed about what it's doing yet. Written at
	// launch when the row is created (see Session.Status) and again by
	// the SessionStart hook.
	SessionStarting SessionStatus = "starting"
	// SessionWorking means claude is mid-turn. No hook reports this;
	// Claude Code fires nothing during a tool call, so only the
	// capture-pane poller ever writes it.
	SessionWorking SessionStatus = "working"
	// SessionIdle is set by the Stop hook — claude finished a turn and
	// is sitting at the input prompt.
	SessionIdle SessionStatus = "idle"
	// SessionBlocked is set by the Notification hook — claude is waiting
	// on the user, typically a permission prompt.
	SessionBlocked SessionStatus = "blocked"
	// SessionEnded is set by the SessionEnd hook. Note this fires on
	// /clear too, where the process keeps running, so it is never the
	// authority on liveness — `tmux has-session` is.
	SessionEnded SessionStatus = "ended"
)

// Session is a Claude Code session launched or resumed against a task.
// ExternalID is the claude --session-id UUID; Label is the task title
// snapshotted at launch time, so sessions still read correctly after a
// rename or delete — the same convention Event.TaskTitle and
// LogEntry.TaskTitle use.
//
// TmuxSession is the name of the tmux session wrapping this one, empty
// when it wasn't launched under tmux (no tmux on $PATH, or a row written
// before tmux-backed launch/attach existed). A non-empty name is a
// candidate for attaching, not a promise the session is still alive —
// only `tmux has-session` answers that.
//
// NeedsRecap marks a session that was backgrounded rather than exited,
// so its recap was deliberately skipped and is still owed. Any tend
// instance drains it once the session is really gone.
//
// Status is what tend last observed about the session and StatusUpdatedAt
// is when that changed; zero only for a row from before rows were written
// at launch. Both are a convenience indicator, deliberately not a source
// of truth (`tmux has-session` is; see SessionEnded). The row is written
// at launch, ahead of the terminal handoff, with Status SessionStarting —
// so the session's own hooks find it from the very first turn, and a
// fresh session reads starting, then idle, without ever being resumed.
//
// Host names the program hosting the session's terminal when it is not
// tend ("devhub"), empty for a session tend launched. A hosted session is
// in no tmux of tend's, so tend cannot attach to, resume or kill it.
//
// StepRunID is set when the session ran a workflow step (it points at
// that step run, see internal/workflow) so the SESSIONS section can say
// which step a session belonged to; nil for an ordinary session.
type Session struct {
	ID              int64
	TaskID          int64
	ExternalID      string
	Cwd             string
	Label           string
	TmuxSession     string
	Host            string
	NeedsRecap      bool
	Status          SessionStatus
	StatusUpdatedAt time.Time
	StartedAt       time.Time
	LastActiveAt    time.Time
	StepRunID       *int64

	// Agent names the agent of a session the daemon runs over ACP, and is
	// empty for every other one. The fields below belong to those.
	Agent string
	// Model and Mode are what the agent last confirmed.
	Model string
	Mode  string
	// StartedBy is the paired device that started it, "" for this machine.
	StartedBy string
	// Holder is the request id of the holder keeping the agent, "" when
	// none is running: the session has ended, or was closed while idle and
	// is resumed by the next prompt.
	Holder string
	// LogOffset is how far the holder's log has been applied.
	LogOffset int64
	// Error is why it last stopped, when nobody asked it to.
	Error string
	// Prompted reports that the agent has taken a prompt: until then it
	// has nothing to resume.
	Prompted bool
	// Unrecapped reports turns since the last recap.
	Unrecapped bool
	// Ending reports that the session was asked to stop.
	Ending bool
}

// PromptState is how far a prompt for an ACP session has got.
type PromptState string

// The prompt states. A prompt is queued until the agent is sent it, then
// taken until the turn ends.
const (
	PromptQueued PromptState = "queued"
	PromptTaken  PromptState = "taken"
	PromptDone   PromptState = "done"
	PromptFailed PromptState = "failed"
)

// SessionPrompt is a prompt accepted for an ACP session.
type SessionPrompt struct {
	ID        int64
	SessionID int64
	DeviceID  string
	RequestID string
	Text      string
	State     PromptState
	// Cancel asks for the turn to be interrupted.
	Cancel bool
	// Result is how the turn ended, nil while it has not, or when it was
	// cut off with its agent.
	Result *TurnResult
}

// TurnResult is how a turn of an agent's ended.
type TurnResult struct {
	// StopReason is why the agent stopped, "" when it answered with Error.
	StopReason string `json:"stop_reason,omitempty"`
	// Text is what it said last.
	Text string `json:"text,omitempty"`
	// Denials counts the tool calls it was refused.
	Denials int    `json:"denials,omitempty"`
	Error   string `json:"error,omitempty"`
	// UsageLimit is set when the account's usage limit is what ended it.
	UsageLimit *UsageLimit `json:"usage_limit,omitempty"`
}

// UsageLimit is a usage limit that waiting lifts.
type UsageLimit struct {
	// ResetsAt is zero when the agent did not say.
	ResetsAt time.Time `json:"resets_at,omitzero"`
}

// StepTranscript is the saved conversation of one session that ran a
// workflow step.
type StepTranscript struct {
	Path       string
	ExternalID string
	// Adopted says `claude -p` started the session, so that its step's
	// stream-json log holds its earlier turns.
	Adopted bool
}

// PermissionOption is one way to answer a permission request.
type PermissionOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// PermissionCancelled is the answer of a permission request that was
// withdrawn: by an interrupt, by the agent, or with its session.
const PermissionCancelled = "cancelled"

// SessionPermission is a tool permission an agent asked for.
type SessionPermission struct {
	ID        int64
	SessionID int64
	// Holder and RPCID name the request: an agent's ids are unique only
	// for one process.
	Holder  string
	RPCID   string
	Title   string
	Detail  string
	Options []PermissionOption
	// Answer is the option chosen, "" while open.
	Answer     string
	DeviceID   string
	CreatedAt  time.Time
	AnsweredAt *time.Time
}

// TaskSession is a Session together with the title and state of the task
// it belongs to, for lists that span tasks — the agents view shows every
// session in a project, and a row there has to say whose it is. Sessions
// listed under one task (ListSessionsForTask) already know, so they stay
// plain Sessions.
type TaskSession struct {
	Session
	TaskTitle string
	TaskState State
}

// Headless reports whether the session ran a workflow step as `claude -p`,
// as steps did before the daemon ran them as sessions of its own (Agent ""):
// it has a step run and no tmux session. Such a session has no pane to
// attach to and no conversation saved, only its step's log.
func (s Session) Headless() bool {
	return s.StepRunID != nil && s.TmuxSession == "" && s.Agent == ""
}

// DefaultCwd is where a new session on a task starts unless someone says
// otherwise, most specific evidence first: the most recently active of its
// sessions' directory (sessions newest first, as ListSessionsForTask
// returns them) — the task has already been worked on somewhere, and that
// choice beats a project-wide default — else its project's default
// directory. "" when neither says; a caller adds its own last resort (the
// TUI, the directory tend was started from).
func DefaultCwd(sessions []Session, project Project) string {
	if len(sessions) > 0 && sessions[0].Cwd != "" {
		return sessions[0].Cwd
	}
	return project.Cwd
}

// SessionTranscript is what is saved of a session's conversation.
type SessionTranscript struct {
	Name   string // of its file
	Size   int64  // the bytes of it committed
	Holder string // the agent running now; "" with none
	Ended  bool
	// Unfinished are the holders whose logs are not saved to their ends.
	Unfinished []string
}

// HolderTranscript is how far one holder's log is saved in its session's
// transcript.
type HolderTranscript struct {
	Holder    string
	SessionID int64
	Name      string // of the session's file
	Size      int64  // the bytes of it committed
	Position  int64  // the log offset whose items are saved
	Done      bool   // saved to the log's end
	// Generation counts the earlier holders of the same name.
	Generation int64
}
