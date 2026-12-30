// Command tend is the entrypoint: it wires the concrete store into the CLI
// and dispatches. Wiring only — behavior lives in internal packages.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/cli"
	"github.com/jwstover/tend/internal/daemon"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/mcpserver"
	"github.com/jwstover/tend/internal/notify"
	"github.com/jwstover/tend/internal/runhost"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/sessionhost"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/tui"
	"github.com/jwstover/tend/internal/version"
)

func main() {
	open := func(ctx context.Context, dbPath string) (cli.Store, error) {
		return store.Open(ctx, dbPath)
	}
	openMCP := func(ctx context.Context, dbPath string) (mcpserver.Store, error) {
		return store.Open(ctx, dbPath)
	}
	openWorkflow := func(ctx context.Context, dbPath string) (cli.WorkflowStore, error) {
		return store.Open(ctx, dbPath)
	}
	openSchedule := func(ctx context.Context, dbPath string) (cli.ScheduleStore, error) {
		return store.Open(ctx, dbPath)
	}
	openTask := func(ctx context.Context, dbPath string) (cli.TaskStore, error) {
		return store.Open(ctx, dbPath)
	}
	runTUI := func(ctx context.Context, dbPath string, projectID *int64) error {
		s, err := store.Open(ctx, dbPath)
		if err != nil {
			return err
		}
		defer s.Close()
		// Live updates are an enhancement, not a requirement: if the
		// watcher can't be opened the TUI still runs, refreshing only on
		// the user's own actions as it always did.
		var watcher tui.ChangeWatcher
		if w, err := s.Watch(ctx); err == nil {
			defer w.Close()
			watcher = w
		}
		return tui.Run(ctx, s, watcher, dbPath, projectID)
	}
	runDaemon := func(ctx context.Context, dbPath string) error {
		// The database's path is known once the daemon has resolved it.
		// legacy waits for, or stops, what `claude -p` steps left running.
		legacy := &runner.ProcExec{}
		var db *store.Store
		sessions := sessionhost.New(sessionhost.Config{
			Agents: acpagent.All(acpagent.Machine{}), Logger: slog.Default(),
			Legacy: legacy, Telemetry: true,
			Notify: func(ctx context.Context, taskID int64, asked string) {
				notifyPermission(ctx, db, taskID, asked)
			},
		})
		host := runhost.New(sessions.Steps(), slog.Default())
		return daemon.Run(ctx, sessions.Options(host.Options(daemon.Options{
			DBPath:  dbPath,
			Version: version.String(),
			Open: func(ctx context.Context, dbPath string) (daemon.Database, error) {
				s, err := store.Open(ctx, dbPath)
				if err != nil {
					return daemon.Database{}, err
				}
				w, err := s.Watch(ctx)
				if err != nil {
					s.Close()
					return daemon.Database{}, err
				}
				legacy.DBPath, db = dbPath, s
				// Agents outlive the daemon in holders (tend task #331).
				// Nothing here can stop the daemon from serving.
				m, err := holder.NewManager(dbPath, slog.Default())
				if err != nil {
					w.Close()
					s.Close()
					return daemon.Database{}, err
				}
				found, err := m.Recover(ctx)
				if err != nil {
					slog.Error("looking for holders", "err", err)
				}
				// The sessions first: the workflow side asks them what
				// was left running.
				sessions.Attach(s, dbPath, m, found)
				host.Attach(s)
				return daemon.Database{
					Changes: w, Requests: s,
					Close: func() error {
						sessions.Close()
						return errors.Join(w.Close(), s.Close())
					},
				}, nil
			},
		})))
	}
	if err := cli.Execute(open, runTUI, openMCP, openWorkflow, openSchedule, openTask, runDaemon); err != nil {
		fmt.Fprintln(os.Stderr, "tend:", err)
		os.Exit(1)
	}
}

// notifyPermission tells the user a workflow step is waiting to be allowed
// something. It is best effort, like every notification.
func notifyPermission(ctx context.Context, s *store.Store, taskID int64, asked string) {
	title := fmt.Sprintf("tend: #%d needs permission", taskID)
	if t, err := s.GetTask(ctx, taskID); err == nil {
		title = fmt.Sprintf("tend: #%d %s", t.ID, t.Title)
	}
	activate, _ := s.NotifyActivateBundleID(ctx)
	err := notify.Send(ctx, notify.Message{Title: title, Body: "A workflow step asks: " + asked, Activate: activate})
	if err != nil && !errors.Is(err, notify.ErrUnsupported) {
		slog.Warn("notifying", "err", err)
	}
}
