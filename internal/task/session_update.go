package task

// SessionUpdate is what the daemon learned from one record of a session's
// holder log, saved together with how far the log has been read. A zero
// field changes nothing.
type SessionUpdate struct {
	// Offset is the log offset after the record.
	Offset int64
	Status SessionStatus
	// Error replaces why the session last failed; nil leaves it.
	Error *string
	// Model and Mode are what the agent confirmed.
	Model, Mode string
	// ExternalID replaces the agent's id for the session.
	ExternalID string
	// Prompt moves a prompt on.
	Prompt      int64
	PromptState PromptState
	// Result is how Prompt's turn ended.
	Result *TurnResult
	// Turn counts a turn the agent has finished taking a prompt for.
	Turn bool
	// Permission is a new request.
	Permission *SessionPermission
	// Withdrawn is the RPC id of a request the agent no longer waits for.
	Withdrawn string
	// CancelPermissions closes every open request.
	CancelPermissions bool
	// Recap logs a recap on the task and renames the session.
	Recap *SessionRecap
}

// SessionRecap is an agent's account of what its session did.
type SessionRecap struct {
	// Note is the log entry, "" to log nothing.
	Note string
	// Label is the session's new label, "" to keep the old one.
	Label string
}
