package cli

import (
	"context"
	"io"

	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/version"
)

// RunControl is what `tend workflow` and `tend schedule` ask of the daemon,
// which drives every workflow run. *daemonclient.Runs satisfies it.
type RunControl interface {
	Ping(ctx context.Context) error
	Start(ctx context.Context, workflowID, taskID int64, cwd string) (int64, error)
	StartSchedule(ctx context.Context, scheduleID int64, dueOnly bool) (runID int64, skipped string, err error)
	Pause(ctx context.Context, id int64) error
	Cancel(ctx context.Context, id int64) error
	Resume(ctx context.Context, id int64, startOver bool) error
	Retry(ctx context.Context, id int64, fresh bool) error
	Decide(ctx context.Context, id int64, outcome, message string) error
	FollowLog(ctx context.Context, id, stepRunID, offset int64) io.ReadCloser
	Close() error
}

// openRuns makes the daemon connection for a database; nothing connects, or
// starts a daemon, until a call is made. A var so tests need no daemon.
var openRuns = func(dbPath string) RunControl {
	return daemonclient.NewRuns(daemonclient.Options{DBPath: dbPath, Version: version.String()})
}

// withRuns runs fn with the daemon of dbPath and drops the connection after.
func withRuns(dbPath string, fn func(RunControl) error) error {
	runs := openRuns(dbPath)
	defer runs.Close()
	return fn(runs)
}
