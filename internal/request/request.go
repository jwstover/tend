// Package request is a change a client asked the daemon to make, as it is
// saved before being acted on (tend tasks #322 section 8, #328): the record
// internal/store persists and internal/daemon settles. Zero I/O, and it
// imports nothing from tend's other packages.
package request

import (
	"errors"
	"time"
)

// State is how far a request got.
type State string

// The states. Every state but Pending is final.
const (
	// Pending is saved and not yet finished.
	Pending State = "pending"
	// Done has the method's result.
	Done State = "done"
	// Refused has the error the request was answered with.
	Refused State = "refused"
	// Unknown is a request that may or may not have happened; it has the
	// outcome_unknown error and is never tried again.
	Unknown State = "outcome_unknown"
)

// Retention is how long a finished request is kept.
const Retention = 30 * 24 * time.Hour

// Record is one saved request.
type Record struct {
	// DeviceID is the paired device that sent it, "" for this machine.
	DeviceID string
	// ID is the client's request_id, unique for its device.
	ID     string
	Method string
	// Params is the parameters as canonical JSON.
	Params []byte
	State  State
	// Result is JSON: the result when Done, the error when Refused or
	// Unknown, empty when Pending.
	Result []byte
}

// Tx is the database bound to the transaction of one request, given to an
// action that only writes the database. It is the store's own type; an
// action asserts it to the interface of the writes it makes.
type Tx any

// ErrExists is saving a request whose device and id are already saved.
var ErrExists = errors.New("request already saved")
