package api

// ErrorKind is the fixed name of an error that clients can rely on; the
// message beside it is for people.
type ErrorKind string

// The error kinds.
const (
	ErrNotFound         ErrorKind = "not_found"
	ErrInvalid          ErrorKind = "invalid"
	ErrNotAllowed       ErrorKind = "not_allowed"
	ErrAlreadyAnswered  ErrorKind = "already_answered"
	ErrBusy             ErrorKind = "busy" // someone else is driving
	ErrEnded            ErrorKind = "ended"
	ErrUnsupported      ErrorKind = "unsupported"
	ErrAgentUnavailable ErrorKind = "agent_unavailable"
	ErrOutcomeUnknown   ErrorKind = "outcome_unknown"
)

// Values lists the kinds for the schema.
func (ErrorKind) Values() []string {
	return values(ErrNotFound, ErrInvalid, ErrNotAllowed, ErrAlreadyAnswered, ErrBusy,
		ErrEnded, ErrUnsupported, ErrAgentUnavailable, ErrOutcomeUnknown)
}

// ErrorCode is the JSON-RPC error code of every error that has a kind. The
// codes JSON-RPC reserves (parse error, unknown method, ...) keep their
// own meaning.
const ErrorCode = -32000

// ErrorData is the data member of a JSON-RPC error.
type ErrorData struct {
	Kind ErrorKind `json:"kind"`
	// Answer is the winning answer, sent with already_answered.
	Answer *ApprovalAnswer `json:"answer,omitempty"`
	// DaemonVersion and APIVersions are sent when hello finds no API
	// version in common.
	DaemonVersion string `json:"daemon_version,omitempty"`
	APIVersions   []int  `json:"api_versions,omitempty"`
}
