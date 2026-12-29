package runner

// Steps used to be run as `claude -p` (tend task #329), each writing to its
// log file, where there is systemd in a scope of its own, with a small record
// beside the log. A daemon that replaces one of those finds here what it left
// running, and waits for it or stops it. Nothing starts such a step now.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/unit"
)

// ErrDetach is the cancel cause for a daemon that is stopping: running
// steps are to be left alone. Any other cancellation is a pause or cancel
// and stops the step.
var ErrDetach = errors.New("the daemon is stopping")

// recordSuffix ends a step run's attempt record, beside its log.
const recordSuffix = ".proc.json"

const (
	// stopGrace is how long a stopped step has between SIGTERM and SIGKILL.
	stopGrace = 5 * time.Second
	// recoverPoll is how often an adopted process is looked for.
	recoverPoll = 300 * time.Millisecond
)

// ProcExec deals with the step processes an earlier tend started for the
// database at DBPath.
type ProcExec struct {
	DBPath string
}

// attempt is the record of one claude process.
type attempt struct {
	DB        string `json:"db"`
	RunID     int64  `json:"run_id"`
	StepRunID int64  `json:"step_run_id"`
	Session   string `json:"session"`
	Unit      string `json:"unit,omitempty"`
	// PID and Start identify the process; Start guards against the pid
	// having been given to another. Both are zero once it is over.
	PID    int    `json:"pid,omitempty"`
	Start  string `json:"start,omitempty"`
	Nudged bool   `json:"nudged,omitempty"`
	Offset int64  `json:"log_offset"`
	// Live is set from before the start until the process is known to be
	// over.
	Live  bool     `json:"live,omitempty"`
	Temps []string `json:"temps,omitempty"`
}

func recordPath(logPath string) string {
	return strings.TrimSuffix(logPath, filepath.Ext(logPath)) + recordSuffix
}

func writeAttempt(logPath string, a attempt) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	path := recordPath(logPath)
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return fmt.Errorf("recording the step's process: %w", err)
	}
	return os.Rename(path+".tmp", path)
}

func readAttempt(path string) (attempt, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return attempt{}, false
	}
	var a attempt
	if json.Unmarshal(b, &a) != nil {
		return attempt{}, false
	}
	return a, true
}

// settleAttempt marks the attempt's process over. The record stays: its
// offset says where the attempt's output starts.
func (ProcExec) settleAttempt(logPath string, a attempt) {
	for _, f := range a.Temps {
		if f != "" {
			_ = os.Remove(f)
		}
	}
	a.Live, a.PID, a.Start, a.Temps = false, 0, "", nil
	_ = writeAttempt(logPath, a)
}

// Recover deals with the latest attempt at a step run. A process in a unit
// is waited for. One without (no systemd) is stopped, and the runner then
// resumes its session.
func (e ProcExec) Recover(ctx context.Context, req StepExec) (Recovery, error) {
	logPath := req.StepRun.LogPath
	if logPath == "" {
		return Recovery{}, nil
	}
	a, ok := readAttempt(recordPath(logPath))
	if !ok || a.DB != e.DBPath || a.StepRunID != req.StepRun.ID {
		return Recovery{}, nil
	}
	stale := a.Session != req.StepRun.SessionExternalID
	if a.Live {
		// No pid: its daemon died just as it started the process. It may
		// still be on its way into its unit, which therefore cannot say.
		if a.PID == 0 {
			if pid := findStarted(a.Session); pid != 0 {
				a.PID, a.Start = pid, processStart(pid)
			}
		}
		if a.Unit == "" || stale {
			stopAttempt(a)
		}
		for running(a) {
			select {
			case <-ctx.Done():
				if errors.Is(context.Cause(ctx), ErrDetach) {
					return Recovery{}, ctx.Err()
				}
				stopAttempt(a)
				e.settleAttempt(logPath, a)
				return Recovery{}, ctx.Err()
			case <-time.After(recoverPoll):
			}
		}
		e.settleAttempt(logPath, a)
	}
	if stale {
		return Recovery{}, nil
	}
	res, found := loggedResult(logPath, a.Offset)
	return Recovery{Found: found, Result: res, Nudged: a.Nudged, LogOffset: a.Offset}, nil
}

// Stop stops whatever is left running of a step run.
func (e ProcExec) Stop(logPath string) {
	if a, ok := readAttempt(recordPath(logPath)); ok && a.DB == e.DBPath && a.Live {
		stopAttempt(a)
		e.settleAttempt(logPath, a)
	}
}

// Leftover is a step process that a record says is still running.
type Leftover struct {
	RunID, StepRunID int64
	LogPath          string
}

// Leftovers lists the steps of this database recorded as running, for a
// starting daemon to stop the ones nobody wants any more.
func (e ProcExec) Leftovers() []Leftover {
	probe, err := agent.StepLogPath(0, 0)
	if err != nil {
		return nil
	}
	paths, _ := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(probe)), "*", "*"+recordSuffix))
	var out []Leftover
	for _, p := range paths {
		a, ok := readAttempt(p)
		if ok && a.DB == e.DBPath && a.Live {
			out = append(out, Leftover{RunID: a.RunID, StepRunID: a.StepRunID,
				LogPath: strings.TrimSuffix(p, recordSuffix) + ".jsonl"})
		}
	}
	return out
}

// findStarted looks for the headless claude (or the systemd-run about to
// become it) started for session, 0 when there is none. Its arguments carry
// the session id, which nothing else does.
func findStarted(session string) int {
	if session == "" {
		return 0
	}
	matches := func(args []string) bool {
		return slices.Contains(args, "-p") && slices.Contains(args, session)
	}
	if procs, err := filepath.Glob("/proc/[0-9]*/cmdline"); err == nil && len(procs) > 0 {
		for _, p := range procs {
			b, err := os.ReadFile(p)
			if err != nil || !matches(strings.Split(string(b), "\x00")) {
				continue
			}
			if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(p))); err == nil {
				return pid
			}
		}
		return 0
	}
	out, err := exec.Command("ps", "-A", "-ww", "-o", "pid=,args=").Output()
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) > 1 && matches(f[1:]) {
			pid, _ := strconv.Atoi(f[0])
			return pid
		}
	}
	return 0
}

// running reports whether the attempt's process is still there. With no
// pid to go by, only its unit can tell.
func running(a attempt) bool {
	if a.PID == 0 {
		return a.Unit != "" && unit.Active(a.Unit)
	}
	return a.Start != "" && processStart(a.PID) == a.Start
}

// stopAttempt ends the process and everything it started: SIGTERM, then
// SIGKILL for what stays.
func stopAttempt(a attempt) {
	if a.Unit != "" {
		_ = unit.Stop(context.Background(), a.Unit)
	}
	if a.PID == 0 || !running(a) {
		return
	}
	_ = syscall.Kill(-a.PID, syscall.SIGTERM)
	deadline := time.Now().Add(stopGrace)
	for running(a) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(-a.PID, syscall.SIGKILL)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// processStart is when the process pid was started, "" when there is none
// (a zombie counts as none). It reads /proc, and asks ps where there is no
// /proc.
func processStart(pid int) string {
	if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		// Fields after the command name, which may itself hold spaces:
		// state is the first, start time the twentieth.
		i := bytes.LastIndexByte(b, ')')
		if i < 0 {
			return ""
		}
		f := strings.Fields(string(b[i+1:]))
		if len(f) < 20 || f[0] == "Z" {
			return ""
		}
		return f[19]
	}
	if _, err := os.Stat("/proc/self/stat"); err == nil {
		return ""
	}
	out, err := exec.Command("ps", "-o", "stat=,lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	stat, start, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	if strings.HasPrefix(stat, "Z") {
		return ""
	}
	return strings.TrimSpace(start)
}
