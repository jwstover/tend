// Package cli holds the cobra command tree. It consumes the persistence
// layer through the Store interface below and never touches SQL.
package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/mcpserver"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/version"
)

// Store is the slice of the persistence layer the CLI needs.
type Store interface {
	AddTask(ctx context.Context, title string) (task.Task, error)
	AddTaskIn(ctx context.Context, projectID int64, title string) (task.Task, error)
	AddTaskWithBody(ctx context.Context, title, body string) (task.Task, error)
	AddTaskWithBodyIn(ctx context.Context, projectID int64, title, body string) (task.Task, error)
	AddChild(ctx context.Context, parentID int64, title string) (task.Task, error)
	AppendBody(ctx context.Context, id int64, text string) error
	ListLive(ctx context.Context, projectID *int64) ([]task.Task, error)
	ListLiveWithCompleted(ctx context.Context, projectID *int64) ([]task.Task, error)
	ChildCounts(ctx context.Context) (map[int64]task.ChildCount, error)
	ListSessionsForProject(ctx context.Context, projectID *int64) ([]task.TaskSession, error)
	TagsByTask(ctx context.Context) (map[int64][]string, error)
	GetProject(ctx context.Context, id int64) (task.Project, error)
	ProjectByName(ctx context.Context, name string) (task.Project, error)
	ListProjects(ctx context.Context) ([]task.Project, error)
	CreateProject(ctx context.Context, name string) (task.Project, error)
	RenameProject(ctx context.Context, id int64, name string) error
	SetProjectArchived(ctx context.Context, id int64, archived bool) error
	SetProjectCwd(ctx context.Context, id int64, cwd string) error
	DeleteProject(ctx context.Context, id int64) error
	ListEvents(ctx context.Context, from, to time.Time) ([]task.Event, error)
	AddLogEntry(ctx context.Context, taskID *int64, body string) (task.LogEntry, error)
	ListLogEntries(ctx context.Context, from, to time.Time) ([]task.LogEntry, error)
	SetSessionStatus(ctx context.Context, externalID string, status task.SessionStatus) error
	Close() error
}

// StoreFactory opens a Store at the given database path. main wires the
// concrete implementation in; commands call it lazily after flag parsing.
type StoreFactory func(ctx context.Context, dbPath string) (Store, error)

// TUIRunner launches the TUI against the database at dbPath and blocks
// until it exits. projectID is the project to open on; nil restores the one
// last selected. main wires it so cli never imports the tui package.
type TUIRunner func(ctx context.Context, dbPath string, projectID *int64) error

// DaemonRunner serves the daemon of the database at dbPath until ctx ends or
// a client stops it. main wires it, as with TUIRunner.
type DaemonRunner func(ctx context.Context, dbPath string) error

// Execute builds the command tree and runs it.
func Execute(open StoreFactory, runTUI TUIRunner, openMCP MCPStoreFactory, openWorkflow WorkflowStoreFactory, openSchedule ScheduleStoreFactory, openTask TaskStoreFactory, runDaemon DaemonRunner) error {
	return newRootCmd(open, runTUI, openMCP, openWorkflow, openSchedule, openTask, runDaemon).Execute()
}

func newRootCmd(open StoreFactory, runTUI TUIRunner, openMCP MCPStoreFactory, openWorkflow WorkflowStoreFactory, openSchedule ScheduleStoreFactory, openTask TaskStoreFactory, runDaemon DaemonRunner) *cobra.Command {
	var dbPath, projectName string

	openHere := func(ctx context.Context) (Store, error) {
		return open(ctx, resolveDBPath(dbPath))
	}
	root := &cobra.Command{
		Use:           "tend",
		Short:         "tend is a terminal-native personal task tracker",
		Version:       version.String(),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var projectID *int64
			// Changed, not non-empty: a blank name is an error, not
			// the same as leaving the flag out.
			if cmd.Flags().Changed("project") {
				id, err := startupProject(cmd.Context(), openHere, projectName)
				if err != nil {
					return err
				}
				projectID = &id
			}
			return runTUI(cmd.Context(), resolveDBPath(dbPath), projectID)
		},
	}
	root.PersistentFlags().StringVar(&dbPath, "db", "",
		"path to the SQLite database (default $TEND_DB, then "+
			"$XDG_DATA_HOME/tend/tend.db)")
	// Not persistent: add and ls have a --project of their own, and it means
	// nothing to the other commands.
	root.Flags().StringVarP(&projectName, "project", "p", "",
		"open the TUI on a named project instead of the last selected one")

	openMCPHere := func(ctx context.Context) (mcpserver.Store, error) {
		return openMCP(ctx, resolveDBPath(dbPath))
	}
	openWorkflowHere := func(ctx context.Context) (WorkflowStore, error) {
		return openWorkflow(ctx, resolveDBPath(dbPath))
	}
	openScheduleHere := func(ctx context.Context) (ScheduleStore, error) {
		return openSchedule(ctx, resolveDBPath(dbPath))
	}
	openTaskHere := func(ctx context.Context) (TaskStore, error) {
		return openTask(ctx, resolveDBPath(dbPath))
	}
	root.AddCommand(newAddCmd(openHere))
	root.AddCommand(newShowCmd(openTaskHere))
	root.AddCommand(newStateCmd(openTaskHere))
	root.AddCommand(newAppendCmd(openTaskHere))
	root.AddCommand(newBodyCmd(openTaskHere))
	root.AddCommand(newSessionCmd(openTaskHere, func() string { return resolveDBPath(dbPath) }))
	root.AddCommand(newDaemonCmd(runDaemon, func() string { return resolveDBPath(dbPath) }))
	root.AddCommand(newAuthCmd())
	root.AddCommand(newHoldCmd())
	root.AddCommand(newLsCmd(openHere))
	root.AddCommand(newProjectsCmd(openHere))
	root.AddCommand(newStandupCmd(openHere))
	root.AddCommand(newUsageCmd())
	root.AddCommand(newLogCmd(openHere))
	root.AddCommand(newMcpCmd(openMCPHere))
	root.AddCommand(newAgentCmd(acpagent.Machine{}))
	root.AddCommand(newAgentHookCmd(openHere))
	root.AddCommand(newWorkflowCmd(openWorkflowHere, func() string { return resolveDBPath(dbPath) }))
	root.AddCommand(newScheduleCmd(openScheduleHere, func() string { return resolveDBPath(dbPath) }))
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the tend version",
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintln(cmd.OutOrStdout(), version.String())
		},
	})
	return root
}

// startupProject resolves the project the TUI was asked to open on. The
// store is closed again before the TUI opens its own.
func startupProject(ctx context.Context, open func(context.Context) (Store, error), name string) (int64, error) {
	s, err := open(ctx)
	if err != nil {
		return 0, err
	}
	defer s.Close()
	p, err := resolveProject(ctx, s, name)
	if err != nil {
		return 0, err
	}
	return p.ID, nil
}

// resolveDBPath picks the database location: --db flag, then TEND_DB, then
// the XDG data directory.
func resolveDBPath(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if env := os.Getenv("TEND_DB"); env != "" {
		return env
	}
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			// No home directory to anchor to; fall back to the
			// working directory rather than failing capture.
			return "tend.db"
		}
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "tend", "tend.db")
}
