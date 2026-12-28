// Package api is the local API of tend's node daemon written down as Go
// types: its methods, records, events, streams and error kinds (tend task
// #322). openrpc.json is generated from these types (make generate), and
// every released copy of it under released/ is compared with the current
// one, so a release cannot break an older client.
//
// Zero I/O, and it imports nothing from tend's other packages: the
// domain's enums are declared again here because the wire format has to
// stay put when the domain moves.
//
// The rules for changing it:
//
//   - A JSON field is optional when its tag says omitempty, and required
//     otherwise. A pointer field must say omitempty: absent, never null.
//   - A required list is sent as [], never null.
//   - Allowed: new methods, events, optional parameters, result fields and
//     enum values. So clients must ignore what they don't know.
//   - Breaking: removing or renaming anything, changing a type, adding a
//     required parameter, making an open method local only.
package api

// Version is the API version these types describe. hello negotiates it.
const Version = 1

// Every frame on a connection is a 4-byte length, a 1-byte type and a
// body. A JSON frame's body is a JSON-RPC 2.0 message; a stream frame's
// is a 4-byte stream number followed by raw bytes. The length is
// big-endian and counts the body only.
//
// A stream starts with no credit: the daemon sends nothing until the client
// grants some with stream.credit. A stream frame with no bytes after the
// number ends the stream; a stream cut off by a dropped connection never
// gets one.
const (
	FrameJSON   byte = 0
	FrameStream byte = 1
)

// HeartbeatSeconds is how often a subscribed connection gets a heartbeat.
const HeartbeatSeconds = 15

// Ids are opaque strings: a client compares and echoes them, and reads
// nothing into them. A task's #N is a separate task_number field.
type (
	TaskID     string
	SessionID  string
	TerminalID string
	WorkflowID string
	StepID     string
	RunID      string
	StepRunID  string
	ScheduleID string
	ApprovalID string
	DeviceID   string
)

// RequestID is chosen by the client on every call that changes something.
// The daemon saves it before acting, and a repeat returns the first result.
type RequestID string

// Access says who may call a method or receive an event. The zero value is
// invalid on purpose: every method has to say.
type Access string

// The two access marks. There are no other levels.
const (
	// AccessOpen is open to the local machine and to paired devices.
	AccessOpen Access = "open"
	// AccessLocal is local only.
	AccessLocal Access = "local"
)

// Valid reports whether a is one of the two marks.
func (a Access) Valid() bool { return a == AccessOpen || a == AccessLocal }
