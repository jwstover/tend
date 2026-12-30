package agent

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// streamFixture is a trimmed copy of a real `claude -p --output-format
// stream-json --verbose` run (claude 2.1.267): the event types in the
// order they arrived, with the result event's bulk removed.
const streamFixture = `{"type":"system","subtype":"status","status":null,"session_id":"8c9ba8fe-daf9-4ac7-b691-36bf60b52168","uuid":"c1"}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed"},"uuid":"c2","session_id":"8c9ba8fe-daf9-4ac7-b691-36bf60b52168"}
{"type":"system","subtype":"init","cwd":"/tmp/work","session_id":"8c9ba8fe-daf9-4ac7-b691-36bf60b52168","model":"claude-haiku-4-5-20251001","permissionMode":"default"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"..."}]},"session_id":"8c9ba8fe-daf9-4ac7-b691-36bf60b52168"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"pong"}]},"session_id":"8c9ba8fe-daf9-4ac7-b691-36bf60b52168"}
{"type":"result","subtype":"success","is_error":false,"duration_ms":1793,"num_turns":1,"result":"pong","session_id":"8c9ba8fe-daf9-4ac7-b691-36bf60b52168","total_cost_usd":0.02241385,"permission_denials":[],"uuid":"b7"}
`

func TestParseStreamResult(t *testing.T) {
	got, err := ParseStream(strings.NewReader(streamFixture))
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	want := HeadlessResult{
		Found:     true,
		Text:      "pong",
		Subtype:   "success",
		SessionID: "8c9ba8fe-daf9-4ac7-b691-36bf60b52168",
		NumTurns:  1,
		CostUSD:   0.02241385,
		RateLimit: RateLimit{Status: "allowed"},
	}
	if got != want {
		t.Errorf("ParseStream = %+v, want %+v", got, want)
	}
	text, err := got.ResultOrError()
	if err != nil || text != "pong" {
		t.Errorf("ResultOrError = (%q, %v), want (pong, nil)", text, err)
	}
	if _, limited := got.UsageLimited(); limited {
		t.Error("UsageLimited = true for a successful result under an allowed limit")
	}
}

// usageLimitFixture is the tail of a real step log (tend run 23) whose
// session was cut off by the 5-hour usage limit: a rejected
// rate_limit_event, the synthetic "You've hit your ..." message, and an
// error result carrying the API's 429.
const usageLimitFixture = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":1789587000,"rateLimitType":"five_hour"},"session_id":"s1"}
{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1789587000,"rateLimitType":"five_hour","overageStatus":"rejected","isUsingOverage":false,"unifiedWindows":{"five_hour":{"utilization":1.04,"resetsAt":1789587000},"seven_day":{"utilization":0.22,"resetsAt":1789700400}}},"session_id":"s1"}
{"type":"assistant","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"You've hit your session limit · resets 12:40pm (America/New_York)"}]},"session_id":"s1"}
{"type":"result","subtype":"success","is_error":true,"api_error_status":429,"terminal_reason":"api_error","result":"You've hit your session limit · resets 12:40pm (America/New_York)","session_id":"s1","num_turns":40}
`

func TestParseStreamUsageLimit(t *testing.T) {
	got, err := ParseStream(strings.NewReader(usageLimitFixture))
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	if got.APIErrorStatus != 429 {
		t.Errorf("APIErrorStatus = %d, want 429", got.APIErrorStatus)
	}
	wantLimit := RateLimit{Status: RateLimitRejected, Type: "five_hour", ResetsAt: time.Unix(1789587000, 0)}
	if got.RateLimit != wantLimit {
		t.Errorf("RateLimit = %+v, want the last (rejected) event %+v", got.RateLimit, wantLimit)
	}
	resets, limited := got.UsageLimited()
	if !limited || !resets.Equal(wantLimit.ResetsAt) {
		t.Errorf("UsageLimited = (%v, %v), want (%v, true)", resets, limited, wantLimit.ResetsAt)
	}
}

// Either signal alone marks a usage limit: a 429 with no rate_limit_event
// (reset time unknown), or a rejected event on an error result. Neither
// counts on a result that is not an error.
func TestUsageLimitedSignals(t *testing.T) {
	reset := time.Unix(1789587000, 0)
	for _, tc := range []struct {
		name      string
		res       HeadlessResult
		limited   bool
		wantReset time.Time
	}{
		{"429 without an event", HeadlessResult{Found: true, IsError: true, APIErrorStatus: 429}, true, time.Time{}},
		{"rejected event without a status", HeadlessResult{Found: true, IsError: true, RateLimit: RateLimit{Status: RateLimitRejected, ResetsAt: reset}}, true, reset},
		{"other API error", HeadlessResult{Found: true, IsError: true, APIErrorStatus: 500, RateLimit: RateLimit{Status: "allowed"}}, false, time.Time{}},
		{"success under a rejected event", HeadlessResult{Found: true, RateLimit: RateLimit{Status: RateLimitRejected}}, false, time.Time{}},
		{"no result", HeadlessResult{APIErrorStatus: 429}, false, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resets, limited := tc.res.UsageLimited()
			if limited != tc.limited || !resets.Equal(tc.wantReset) {
				t.Errorf("UsageLimited = (%v, %v), want (%v, %v)", resets, limited, tc.wantReset, tc.limited)
			}
		})
	}
}

// A step with no permission mode has its tool calls denied but still ends
// "success" — the denials list is the only signal, so it must be counted.
func TestParseStreamCountsPermissionDenials(t *testing.T) {
	line := `{"type":"result","subtype":"success","is_error":false,"result":"Permission is pending.",` +
		`"permission_denials":[{"tool_name":"Write","tool_use_id":"toolu_1","tool_input":{}},{"tool_name":"Bash","tool_use_id":"toolu_2","tool_input":{}}]}`
	got, err := ParseStream(strings.NewReader(line + "\n"))
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	if got.PermissionDenials != 2 {
		t.Errorf("PermissionDenials = %d, want 2", got.PermissionDenials)
	}
	if got.IsError {
		t.Error("IsError should be false: claude reports a denied run as success")
	}
}

func TestParseStreamErrorResult(t *testing.T) {
	line := `{"type":"result","subtype":"error_max_turns","is_error":true,"result":"ran out of turns","num_turns":10}`
	got, err := ParseStream(strings.NewReader(line))
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	if !got.Found || !got.IsError || got.Subtype != "error_max_turns" {
		t.Errorf("ParseStream = %+v, want an error result", got)
	}
	text, err := got.ResultOrError()
	if err == nil || text != "ran out of turns" {
		t.Errorf("ResultOrError = (%q, %v), want the text and an error", text, err)
	}
}

// Garbage, blank lines, and a truncated final line — what a killed
// process leaves behind — must not hide a result that came before them,
// and a stream with no result is Found false, not an error.
func TestParseStreamTolerates(t *testing.T) {
	stream := "\n" + streamFixture + "not json at all\n" + `{"type":"result","subtype":"succ`
	got, err := ParseStream(strings.NewReader(stream))
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	if !got.Found || got.Text != "pong" {
		t.Errorf("ParseStream = %+v, want the earlier pong result", got)
	}

	none, err := ParseStream(strings.NewReader(`{"type":"system","subtype":"init"}` + "\nplain text\n"))
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	if none.Found {
		t.Errorf("Found = true for a stream with no result event: %+v", none)
	}
	if _, err := none.ResultOrError(); !errors.Is(err, ErrNoResult) {
		t.Errorf("ResultOrError err = %v, want ErrNoResult", err)
	}
}

func TestStepLogPath(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "/data")
	got, err := StepLogPath(7, 42)
	if err != nil {
		t.Fatalf("StepLogPath: %v", err)
	}
	if want := filepath.Join("/data", "tend", "runs", "7", "42.jsonl"); got != want {
		t.Errorf("StepLogPath = %q, want %q", got, want)
	}

	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", "/home/u")
	got, err = StepLogPath(7, 42)
	if err != nil {
		t.Fatalf("StepLogPath: %v", err)
	}
	if want := filepath.Join("/home/u", ".local", "share", "tend", "runs", "7", "42.jsonl"); got != want {
		t.Errorf("StepLogPath = %q, want %q", got, want)
	}
}

// The runner's own log sits beside the step logs of its run.
func TestRunnerLogPath(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "/data")
	got, err := RunnerLogPath(7)
	if err != nil {
		t.Fatalf("RunnerLogPath: %v", err)
	}
	if want := filepath.Join("/data", "tend", "runs", "7", "runner.log"); got != want {
		t.Errorf("RunnerLogPath = %q, want %q", got, want)
	}
}

// claude reports a --resume of a session it never had as an error result,
// which must not read as the step having run and failed.
func TestParseStreamNoSuchSession(t *testing.T) {
	line := `{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0,"startup_failure_reason":"resume_target_not_found"}`
	got, err := ParseStream(strings.NewReader(line))
	if err != nil || !got.Found || !got.NoSession {
		t.Fatalf("ParseStream = %+v, %v; want NoSession", got, err)
	}
}
