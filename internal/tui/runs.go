package tui

// Workflow runs are driven by the daemon (tend task #329): the TUI changes
// them through it, and reads them from the database as before.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/version"
	"github.com/jwstover/tend/internal/workflow"
)

// RunControl is what the TUI asks of the daemon. *daemonclient.Runs
// satisfies it.
type RunControl interface {
	Ping(ctx context.Context) error
	Start(ctx context.Context, workflowID, taskID int64, cwd string) (int64, error)
	StartSchedule(ctx context.Context, scheduleID int64, dueOnly bool) (runID int64, skipped string, err error)
	Pause(ctx context.Context, id int64) error
	Cancel(ctx context.Context, id int64) error
	Resume(ctx context.Context, id int64, startOver bool) error
	Retry(ctx context.Context, id int64, fresh bool) error
	FinishStep(ctx context.Context, id int64, outcome, deliverable string) error
	Decide(ctx context.Context, id int64, outcome, message string) error
	Driving(ctx context.Context, id int64) (bool, error)
	StopSession(ctx context.Context, id int64) error
	FollowLog(ctx context.Context, id, stepRunID, offset int64) io.ReadCloser
	Close() error
}

// openRuns makes the daemon connection for a database; nothing connects, or
// starts a daemon, until a call is made. A var so tests need no daemon.
var openRuns = func(dbPath string) RunControl {
	return daemonclient.NewRuns(daemonclient.Options{DBPath: dbPath, Version: version.String()})
}

// needsDaemon reports whether a run is one the daemon should be working on
// now. A run with a tmux session belongs to a runner started before the
// daemon.
func needsDaemon(run workflow.Run) bool {
	return run.TmuxSession == "" && run.State != workflow.RunPaused && !run.State.Terminal()
}

// daemonKeepInterval is how often the daemon is looked for while there are
// runs for it to drive.
const daemonKeepInterval = 5 * time.Second

// runDaemonKeeper starts a daemon again when live runs or sessions have
// none, until ctx ends. With nothing to drive it does not touch the daemon
// at all.
func runDaemonKeeper(ctx context.Context, s Store, runs RunControl, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		active, err := s.ListActiveRuns(ctx)
		needed := err == nil && slices.ContainsFunc(active, needsDaemon)
		if !needed {
			// An agent in a holder carries on without the daemon, but
			// nothing is delivered to it until there is one.
			held, err := s.HeldSessions(ctx)
			needed = err == nil && len(held) > 0
		}
		if needed {
			_ = runs.Ping(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// --- following a live step's log (run.log) ----------------------------------

// logFollow is one run.log stream being read into the run view. Only the
// Cmd reading it touches pending and offset.
type logFollow struct {
	stepRunID int64
	path      string
	rc        io.ReadCloser
	cancel    context.CancelFunc
	pending   []byte
	offset    int64 // the byte past the last whole line delivered
}

func (f *logFollow) close() {
	if f == nil {
		return
	}
	f.cancel()
	_ = f.rc.Close()
}

// startLogFollow opens the stream of a live step's log from offset.
func (a app) startLogFollow(runID, stepRunID int64, path string, offset int64) *logFollow {
	ctx, cancel := context.WithCancel(a.ctx)
	return &logFollow{
		stepRunID: stepRunID, path: path, offset: offset, cancel: cancel,
		rc: &lazyReader{open: func() io.ReadCloser { return a.runs.FollowLog(ctx, runID, stepRunID, offset) }},
	}
}

// lazyReader opens on first Read, so that connecting to the daemon happens
// in the Cmd and not in Update.
type lazyReader struct {
	open func() io.ReadCloser
	rc   io.ReadCloser
}

func (l *lazyReader) Read(p []byte) (int, error) {
	if l.rc == nil {
		l.rc = l.open()
	}
	return l.rc.Read(p)
}

// Close leaves the stream to its context: it may be called from Update
// while a Read is under way.
func (l *lazyReader) Close() error { return nil }

// next waits for more of the log. A stream that fails falls back to reading
// the file, so the pane does not depend on the daemon.
func (f *logFollow) next() tea.Cmd {
	return func() tea.Msg {
		buf := make([]byte, 32*1024)
		n, err := f.rc.Read(buf)
		from := f.offset
		if n == 0 && err != nil && !errors.Is(err, io.EOF) {
			msg := loadRunLog(f.stepRunID, f.path, from)()
			if m, ok := msg.(runLogLoadedMsg); ok {
				m.follow, m.done = f, true
				return m
			}
			return msg
		}
		msg := runLogLoadedMsg{stepRunID: f.stepRunID, path: f.path, from: from, to: from, follow: f, done: err != nil}
		f.pending = append(f.pending, buf[:n]...)
		end := bytes.LastIndexByte(f.pending, '\n')
		if end < 0 {
			return msg
		}
		for _, line := range bytes.Split(f.pending[:end], []byte{'\n'}) {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			msg.raw = append(msg.raw, string(line))
			msg.rendered = append(msg.rendered, agent.RenderStreamLine(line)...)
		}
		f.offset += int64(end + 1)
		f.pending = bytes.Clone(f.pending[end+1:])
		msg.to = f.offset
		return msg
	}
}
