package workflow

import (
	"errors"
	"time"
)

// Approval is a gate waiting for, or given, a decision.
type Approval struct {
	ID        int64
	RunID     int64
	StepRunID int64
	TaskID    int64
	Title     string // the step's name
	Detail    string // the gate's input

	// Outcome, Message, DeviceID and AnsweredAt are the answer; all empty
	// while the approval is open.
	Outcome    string
	Message    string
	DeviceID   string // "" for the local machine
	CreatedAt  time.Time
	AnsweredAt *time.Time
}

// ErrApprovalNotFound is an approval id with no record.
var ErrApprovalNotFound = errors.New("approval not found")
