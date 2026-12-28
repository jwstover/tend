package api

import "reflect"

// Event names. Each is a JSON-RPC notification sent after
// events.subscribe, and each carries the whole record, never a difference.
const (
	EventSnapshot        = "snapshot"
	EventSessionChanged  = "session.changed"
	EventRunChanged      = "run.changed"
	EventApprovalChanged = "approval.changed"
	EventTerminalChanged = "terminal.changed"
	EventTasksChanged    = "tasks.changed"
	EventHeartbeat       = "heartbeat"
)

// Seq goes up by one per event sent on a connection. A heartbeat is the
// exception: it repeats the seq of the last event sent.
//
// SnapshotEvent is everything live, sent first after every subscribe.
type SnapshotEvent struct {
	Seq       uint64     `json:"seq"`
	Sessions  []Session  `json:"sessions"`
	Runs      []Run      `json:"runs"`
	Approvals []Approval `json:"approvals"`
	// Terminals is sent to local clients only.
	Terminals []Terminal `json:"terminals,omitempty"`
}

// SessionChangedEvent carries a session that changed.
type SessionChangedEvent struct {
	Seq     uint64  `json:"seq"`
	Session Session `json:"session"`
}

// RunChangedEvent carries a run that changed, with its current step.
type RunChangedEvent struct {
	Seq uint64 `json:"seq"`
	Run Run    `json:"run"`
}

// ApprovalChangedEvent carries an approval, open or answered.
type ApprovalChangedEvent struct {
	Seq      uint64   `json:"seq"`
	Approval Approval `json:"approval"`
}

// TerminalChangedEvent carries a terminal that changed.
type TerminalChangedEvent struct {
	Seq      uint64   `json:"seq"`
	Terminal Terminal `json:"terminal"`
}

// TasksChangedEvent says to read the tasks again.
type TasksChangedEvent struct {
	Seq uint64 `json:"seq"`
}

// HeartbeatEvent carries the current seq.
type HeartbeatEvent struct {
	Seq uint64 `json:"seq"`
}

// Event describes one event: its name, who receives it and what it carries.
type Event struct {
	Name    string
	Access  Access
	Summary string
	Payload reflect.Type
}

func event[P any](name string, access Access, summary string) Event {
	return Event{Name: name, Access: access, Summary: summary, Payload: reflect.TypeFor[P]()}
}

// Events returns every event.
func Events() []Event {
	return []Event{
		event[SnapshotEvent](EventSnapshot, AccessOpen, "Everything live."),
		event[SessionChangedEvent](EventSessionChanged, AccessOpen, "A session changed."),
		event[RunChangedEvent](EventRunChanged, AccessOpen, "A run changed."),
		event[ApprovalChangedEvent](EventApprovalChanged, AccessOpen, "An approval was opened or answered."),
		event[TerminalChangedEvent](EventTerminalChanged, AccessLocal, "A terminal changed."),
		event[TasksChangedEvent](EventTasksChanged, AccessOpen, "Read the tasks again."),
		event[HeartbeatEvent](EventHeartbeat, AccessOpen, "Sent every 15 seconds."),
	}
}
