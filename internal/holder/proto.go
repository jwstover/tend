// Package holder keeps an agent alive without the daemon (tend tasks #322
// and #331). A holder is one small process, `tend hold <dir>`, that owns
// one agent's stdin and stdout and nothing else. It does not parse ACP.
// Everything that crosses either pipe is one record in one append-only log,
// and the log is the protocol:
//
//	< <line>\n          a line the agent wrote
//	> <key> <line>\n    a line a daemon sent, under a key it chose
//	! <json>\n          the session ended (an End); always the last record
//
// A daemon connects to the holder's socket, says which log offset it has
// applied, and gets the log from there on, then live. It sends
// "<key> <line>\n". A key already in the log is ignored, so resending after
// a crash is safe, and a daemon learns that its line was taken by seeing it
// come back in the log. The newest connection wins, and a half-written line
// is dropped. Output goes to the file whether or not anyone is connected,
// so a slow or dead daemon never blocks the agent.
//
// Compatibility. A holder outlives the program that started it, so a newer
// daemon talks to an older holder and, after a downgrade or a binary
// renamed into place, the other way round. ProtocolVersion is exchanged in
// both directions on every connection and written to every file. Changes
// may only add: new JSON fields, which readers ignore when unknown, and new
// record kinds, which readers skip. A holder serves every older client.
//
// Each holder has a directory under <database>.holders, open to the user
// only, which holds the log until the daemon has saved the transcript and
// calls Remove.
package holder

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ProtocolVersion is the version of the socket protocol, the log and the
// files of a holder's directory. minProtocol is the oldest a daemon from
// this build can talk to.
const (
	ProtocolVersion = 1
	minProtocol     = 1
)

// The files of a holder's directory.
const (
	specFile    = "spec.json" // what to run, written before the holder starts
	pidFile     = "pid.json"  // the processes, written by the holder
	lockFile    = "lock"      // locked by the holder for as long as it lives
	logFile     = "log"       // the conversation
	stderrFile  = "stderr"    // the agent's stderr, bounded
	outputFile  = "holder.log"
	reserveFile = "reserve" // space given up to record that the disk is full
)

// The record kinds, the first byte of a log line.
const (
	FromAgent = '<'
	ToAgent   = '>'
	Ended     = '!'
)

// The reasons a session ends.
const (
	ReasonExited      = "exited"       // the agent left by itself
	ReasonStopped     = "stopped"      // the holder was told to stop
	ReasonDiskFull    = "disk_full"    // the log could not be written: no space
	ReasonLogError    = "log_error"    // the log could not be written
	ReasonStartFailed = "start_failed" // the agent never ran
	// ReasonHolderDied is never written: a reader makes it up for a log
	// that stops without an end record.
	ReasonHolderDied = "holder_died"
)

// End is why a session ended.
type End struct {
	Reason   string `json:"reason"`
	Detail   string `json:"detail,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
}

// Record is one record of the log.
type Record struct {
	// Kind is FromAgent, ToAgent, Ended, or a kind a newer holder added,
	// which a reader skips.
	Kind byte
	Key  string // ToAgent only
	Data []byte // the line, without its newline
	End  *End   // Ended only
	// Raw is the whole record as logged, without its newline. It is empty
	// for an end the reader made up.
	Raw []byte
	// Next is the log offset after this record: what to save, together
	// with what was learned from the record, and to resume from.
	Next int64
}

// ParseRecord reads one log line, without its newline. A reader that keeps
// Raw can fold a saved record again.
func ParseRecord(line []byte) Record {
	r := Record{Raw: line}
	if len(line) == 0 {
		return r
	}
	r.Kind = line[0]
	if len(line) >= 2 {
		r.Data = line[2:]
	}
	switch r.Kind {
	case ToAgent:
		key, body, _ := bytes.Cut(r.Data, []byte(" "))
		r.Key, r.Data = string(key), body
	case Ended:
		r.End = &End{}
		if json.Unmarshal(r.Data, r.End) != nil {
			r.End = &End{Reason: string(r.Data)}
		}
	}
	return r
}

// spec is what a holder is to run.
type spec struct {
	Protocol  int       `json:"protocol"`
	DeviceID  string    `json:"device_id,omitempty"`
	RequestID string    `json:"request_id"`
	Argv      []string  `json:"argv"`
	Cwd       string    `json:"cwd"`
	Socket    string    `json:"socket"`
	Unit      string    `json:"unit,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// pids identify a holder's processes. A pid can be reused, so each goes
// with its start time.
type pids struct {
	Protocol   int    `json:"protocol"`
	PID        int    `json:"pid"`
	Start      string `json:"start"`
	AgentPID   int    `json:"agent_pid,omitempty"`
	AgentStart string `json:"agent_start,omitempty"`
}

// hello is the first line each side of a connection sends.
type hello struct {
	Protocol int   `json:"protocol"`
	From     int64 `json:"from"`
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

func inDir(dir, name string) string { return filepath.Join(dir, name) }
