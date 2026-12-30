package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Workflow steps were run as `claude -p` before they ran over ACP (tend task
// #335), each writing its stream-json to a log. What is here reads those logs,
// and HeadlessResult is still how an attempt at a step ended.

// HeadlessResult is what an attempt at a step leaves behind. Text is the assistant's
// last message — the fallback deliverable when a step never calls
// finish_step. PermissionDenials counts tool calls claude refused for
// want of a permission mode; a step that "succeeded" with denials almost
// certainly did not do its job, which is why it is surfaced separately
// from IsError (which is false in that case).
type HeadlessResult struct {
	// Found reports whether a result event was seen at all. It is false
	// for a stream cut short by a crash, a kill, or a stub that never
	// finished, in which case the other fields are zero.
	Found             bool
	Text              string
	Subtype           string
	IsError           bool
	SessionID         string
	NumTurns          int
	CostUSD           float64
	PermissionDenials int
	// NoSession reports a --resume of a session claude does not have, as
	// after a step was interrupted before claude got going. Nothing of the
	// step ran.
	NoSession bool
	// APIErrorStatus is the HTTP status of the API error that ended the
	// session (429 when a usage limit cut it off), zero when there was none.
	APIErrorStatus int
	// RateLimit is the last rate_limit_event the stream carried before its
	// result; its Status is empty when it carried none (or Found is false).
	RateLimit RateLimit
}

// RateLimit is one rate_limit_event's reading of the account's usage
// limit. Claude Code emits one with every turn; Status is "allowed",
// "allowed_warning" or "rejected", the last meaning the limit was hit.
type RateLimit struct {
	Status string
	// Type names the window, e.g. "five_hour" or "seven_day".
	Type string
	// ResetsAt is when the window resets; zero when the event had none.
	ResetsAt time.Time
}

// RateLimitRejected is the rate_limit_event status of a turn the usage
// limit refused.
const RateLimitRejected = "rejected"

// UsageLimited reports whether the session ended because the account hit
// its usage limit, and when that limit resets (zero when the stream did
// not say). It looks at the structured fields rather than the result
// text, whose wording varies ("session limit", "5-hour limit"): the
// result is an error, and either the API refused with a 429 or the last
// rate_limit_event was rejected.
func (r HeadlessResult) UsageLimited() (resetsAt time.Time, limited bool) {
	if !r.Found || !r.IsError {
		return time.Time{}, false
	}
	if r.APIErrorStatus != 429 && r.RateLimit.Status != RateLimitRejected {
		return time.Time{}, false
	}
	return r.RateLimit.ResetsAt, true
}

// streamEvent is the subset of a stream-json line ParseStream reads:
// `result` events, and `rate_limit_event`s for the usage limit. Every
// other event type (system, assistant, user, ...) and every other field
// is ignored on purpose so the stream can grow without breaking the
// parser.
type streamEvent struct {
	Type              string            `json:"type"`
	Subtype           string            `json:"subtype"`
	IsError           bool              `json:"is_error"`
	Result            string            `json:"result"`
	SessionID         string            `json:"session_id"`
	NumTurns          int               `json:"num_turns"`
	TotalCostUSD      float64           `json:"total_cost_usd"`
	PermissionDenials []json.RawMessage `json:"permission_denials"`
	StartupFailure    string            `json:"startup_failure_reason"`
	APIErrorStatus    int               `json:"api_error_status"`
	RateLimitInfo     *struct {
		Status        string `json:"status"`
		ResetsAt      int64  `json:"resetsAt"`
		RateLimitType string `json:"rateLimitType"`
	} `json:"rate_limit_info"`
}

// ParseStream reads a stream-json log — live from a pipe or after the
// fact from the step's log — and returns the final `result`
// event's fields. Lines that aren't JSON objects, or are events of some
// other type, are skipped rather than failing the parse: a partial last
// line from a killed process must not hide a result that came before it.
// Only a read error is returned as an error; a stream with no result
// event is a HeadlessResult with Found false.
func ParseStream(r io.Reader) (HeadlessResult, error) {
	var acc streamAcc
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		acc.consume(sc.Bytes())
	}
	if err := sc.Err(); err != nil {
		return acc.result(), fmt.Errorf("reading stream-json: %w", err)
	}
	return acc.result(), nil
}

// streamAcc folds stream-json lines into a HeadlessResult: the latest
// result event, with the latest rate_limit_event attached to it.
type streamAcc struct {
	res   HeadlessResult
	limit RateLimit
}

func (a *streamAcc) consume(line []byte) {
	ev, ok := decodeEvent(line)
	if !ok {
		return
	}
	switch ev.Type {
	case "result":
		a.res = resultOf(ev)
	case "rate_limit_event":
		if info := ev.RateLimitInfo; info != nil {
			a.limit = RateLimit{Status: info.Status, Type: info.RateLimitType}
			if info.ResetsAt > 0 {
				a.limit.ResetsAt = time.Unix(info.ResetsAt, 0)
			}
		}
	}
}

func (a *streamAcc) result() HeadlessResult {
	res := a.res
	if res.Found {
		res.RateLimit = a.limit
	}
	return res
}

// decodeEvent decodes one stream-json line, reporting false for anything
// that is not a JSON object.
func decodeEvent(line []byte) (streamEvent, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return streamEvent{}, false
	}
	var ev streamEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return streamEvent{}, false
	}
	return ev, true
}

// resultOf turns a `result` event into a HeadlessResult.
func resultOf(ev streamEvent) HeadlessResult {
	return HeadlessResult{
		Found:             true,
		Text:              ev.Result,
		Subtype:           ev.Subtype,
		IsError:           ev.IsError,
		SessionID:         ev.SessionID,
		NumTurns:          ev.NumTurns,
		CostUSD:           ev.TotalCostUSD,
		PermissionDenials: len(ev.PermissionDenials),
		NoSession:         ev.StartupFailure == "resume_target_not_found",
		APIErrorStatus:    ev.APIErrorStatus,
	}
}

// StepLogPath is where a step run's stream-json log lives:
// ${XDG_DATA_HOME:-~/.local/share}/tend/runs/<run-id>/<step-run-id>.jsonl,
// beside the database in tend's data directory (the same resolution as
// the default --db path, minus TEND_DB, which names a file, not a
// directory). The database stores this path on the step run
// (workflow_step_runs.log_path); the log's content never goes in SQLite.
func StepLogPath(runID, stepRunID int64) (string, error) {
	dir, err := runDir(runID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, strconv.FormatInt(stepRunID, 10)+".jsonl"), nil
}

// RunnerLogPath is where a run's runner writes its own progress log --
// runner.log beside the step logs in the run's directory -- so what the
// runner said survives the tmux session it said it in.
func RunnerLogPath(runID int64) (string, error) {
	dir, err := runDir(runID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "runner.log"), nil
}

// runDir is ${XDG_DATA_HOME:-~/.local/share}/tend/runs/<run-id>.
func runDir(runID int64) (string, error) {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locating run log dir: %w", err)
		}
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "tend", "runs", strconv.FormatInt(runID, 10)), nil
}

// ErrNoResult is returned by ResultOrError when a finished headless step
// produced no result event — the stream was cut short — so a runner can
// tell "the agent said nothing" from "the agent said an empty string".
var ErrNoResult = errors.New("headless step produced no result event")

// ResultOrError turns a HeadlessResult into the runner's fallback
// deliverable: the final text, or an error if there was no result event
// or claude flagged the run as an error. Permission denials are not an
// error here — the text explains what was refused and the runner decides
// how loud to be — but they are the reason callers should look at
// PermissionDenials before treating a "success" as one.
func (r HeadlessResult) ResultOrError() (string, error) {
	if !r.Found {
		return "", ErrNoResult
	}
	if r.IsError {
		return r.Text, fmt.Errorf("headless step ended with %s: %s", r.Subtype, r.Text)
	}
	return r.Text, nil
}
