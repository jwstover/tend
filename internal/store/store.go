// Package store is the persistence layer: the only package that touches
// SQL or the sqlc-generated code. It returns domain types from
// internal/task.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	_ "modernc.org/sqlite"

	"github.com/jwstover/tend/internal/store/gen"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/transcript"
	"github.com/jwstover/tend/internal/workflow"
)

//go:generate sqlc -f ../../sqlc.yaml generate

//go:embed migrations/*.sql
var migrationsFS embed.FS

// sqliteTimeLayout is the format datetime('now') writes (UTC, no zone).
const sqliteTimeLayout = "2006-01-02 15:04:05"

// statusTimeLayout is the format agent_sessions.status_updated_at is
// written in — strftime('%Y-%m-%d %H:%M:%f', 'now'), millisecond
// precision, not sqliteTimeLayout's whole seconds. This column doubles
// as the freshness token section 8.3's poller CAS
// (SetSessionWorkingIfUnchanged / SetSessionIdleIfUnchanged) compares
// against, and whole-second resolution is provably too coarse for that:
// two real writes — a hook and a poll tick — routinely land in the same
// wall-clock second, at which point they produce byte-identical
// sqliteTimeLayout strings and the CAS's "did anything change since I
// read it" check goes blind to the race. Confirmed directly against a
// live sqlite process, not assumed.
const statusTimeLayout = "2006-01-02 15:04:05.000"

// Store wraps the sqlc-generated Queries, owns the DB handle and
// transactions, and translates between gen rows and task domain types.
type Store struct {
	db   *sql.DB
	q    *gen.Queries
	dsn  string // the DSN db was opened with; Watch opens its own handle on it
	path string // the database file, which the transcripts are kept beside
}

// dsnFor builds the driver DSN for a database file: WAL so readers and
// writers in different processes don't block each other, a busy timeout
// so a brief contended write waits instead of failing, and foreign keys
// on so the schema's cascades actually fire.
func dsnFor(path string) string {
	return fmt.Sprintf(
		"file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)",
		url.PathEscape(path),
	)
}

// Open creates the parent directory if needed, opens the SQLite file in
// WAL mode, applies pending migrations, and returns a ready Store.
func Open(ctx context.Context, path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating db directory: %w", err)
	}

	dsn := dsnFor(path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening db %s: %w", path, err)
	}

	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrating db %s: %w", path, err)
	}

	return &Store{db: db, q: gen.New(db), dsn: dsn, path: path}, nil
}

// Close closes the underlying database handle.
func (s *Store) Close() error {
	return s.db.Close()
}

func migrate(ctx context.Context, db *sql.DB) error {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("reading embedded migrations: %w", err)
	}
	provider, err := goose.NewProvider(database.DialectSQLite3, db, sub)
	if err != nil {
		return fmt.Errorf("building migration provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("applying migrations: %w", err)
	}
	return nil
}

// AddTask captures a task into the default project: a bare title,
// everything else defaulted by the schema (state inbox, empty body).
//
// Deliberately not "the active project". A capture with no project named
// lands somewhere fixed and predictable, so `tend add` from any shell
// behaves the same way every time; callers that know where a task belongs
// (the TUI, `tend add -p`) say so through AddTaskIn. This is the same
// principle as AGENTS.md §2 -- capture requires nothing and organization
// is a later, separate act -- applied to the project as well as the state.
func (s *Store) AddTask(ctx context.Context, title string) (task.Task, error) {
	return s.AddTaskIn(ctx, task.DefaultProjectID, title)
}

// AddTaskIn captures a task into a named project, for `tend add -p` and
// the TUI's quick-add against the selected project.
func (s *Store) AddTaskIn(ctx context.Context, projectID int64, title string) (task.Task, error) {
	t, err := task.NormalizeTitle(title)
	if err != nil {
		return task.Task{}, err
	}
	row, err := s.q.CreateTask(ctx, gen.CreateTaskParams{Title: t, ProjectID: projectID})
	if err != nil {
		return task.Task{}, fmt.Errorf("inserting task: %w", err)
	}
	return toDomain(row)
}

// AddTaskWithBody captures a task that arrives with context already
// attached (e.g. an imported Jira ticket): title plus a markdown body,
// everything else defaulted by the schema.
func (s *Store) AddTaskWithBody(ctx context.Context, title, body string) (task.Task, error) {
	return s.AddTaskWithBodyIn(ctx, task.DefaultProjectID, title, body)
}

// AddTaskWithBodyIn is AddTaskWithBody against an explicit project.
func (s *Store) AddTaskWithBodyIn(ctx context.Context, projectID int64, title, body string) (task.Task, error) {
	t, err := task.NormalizeTitle(title)
	if err != nil {
		return task.Task{}, err
	}
	row, err := s.q.CreateTaskWithBody(ctx, gen.CreateTaskWithBodyParams{
		Title: t, BodyMd: body, ProjectID: projectID,
	})
	if err != nil {
		return task.Task{}, fmt.Errorf("inserting task: %w", err)
	}
	return toDomain(row)
}

// ListLive returns the live view: non-terminal, non-hidden states, and
// not snoozed into the future. A nil projectID means every project (the
// projects column's All row); otherwise the view is scoped to that one.
func (s *Store) ListLive(ctx context.Context, projectID *int64) ([]task.Task, error) {
	rows, err := s.q.ListLiveTasks(ctx, projectFilter(projectID))
	if err != nil {
		return nil, fmt.Errorf("listing live tasks: %w", err)
	}
	return toDomainSlice(rows)
}

// ListLiveWithCompleted is ListLive plus the completed (done) tasks and
// the hidden-by-default states (someday), for when the list view has the
// completed section toggled on. Snoozed tasks stay out either way.
func (s *Store) ListLiveWithCompleted(ctx context.Context, projectID *int64) ([]task.Task, error) {
	rows, err := s.q.ListLiveWithCompletedTasks(ctx, projectFilter(projectID))
	if err != nil {
		return nil, fmt.Errorf("listing live tasks with completed: %w", err)
	}
	return toDomainSlice(rows)
}

// AddChild captures a sub-task under an existing task.
func (s *Store) AddChild(ctx context.Context, parentID int64, title string) (task.Task, error) {
	t, err := task.NormalizeTitle(title)
	if err != nil {
		return task.Task{}, err
	}
	// The child's project_id is copied off the parent by the query
	// itself, so a sub-task can never sit in a different project.
	row, err := s.q.CreateChildTask(ctx, gen.CreateChildTaskParams{
		Title:    t,
		ParentID: parentID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		// The insert copies the parent's project, so no parent, no row.
		return task.Task{}, fmt.Errorf("sub-task of %d: %w", parentID, task.ErrTaskNotFound)
	}
	if err != nil {
		return task.Task{}, fmt.Errorf("inserting sub-task of %d: %w", parentID, err)
	}
	return toDomain(row)
}

// ListInbox returns every task still in the inbox state, oldest first.
// This feeds the triage view.
func (s *Store) ListInbox(ctx context.Context, projectID *int64) ([]task.Task, error) {
	rows, err := s.q.ListInboxTasks(ctx, projectFilter(projectID))
	if err != nil {
		return nil, fmt.Errorf("listing inbox tasks: %w", err)
	}
	return toDomainSlice(rows)
}

// ListChildren returns the sub-tasks of a task, oldest first.
func (s *Store) ListChildren(ctx context.Context, parentID int64) ([]task.Task, error) {
	rows, err := s.q.ListChildTasks(ctx, sql.NullInt64{Int64: parentID, Valid: true})
	if err != nil {
		return nil, fmt.Errorf("listing children of task %d: %w", parentID, err)
	}
	return toDomainSlice(rows)
}

// ListProjectTasks returns every task in a project, at any depth and in
// any state, oldest first. It feeds the move-to-parent picker, which
// needs the whole tree rather than the scoped live view.
func (s *Store) ListProjectTasks(ctx context.Context, projectID int64) ([]task.Task, error) {
	rows, err := s.q.ListProjectTasks(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing tasks in project %d: %w", projectID, err)
	}
	return toDomainSlice(rows)
}

// ChildCounts returns per-parent sub-task done/total counts for every
// task that has children. Done children are filtered out of the live
// view, so the list derives its N/M progress from this instead.
func (s *Store) ChildCounts(ctx context.Context) (map[int64]task.ChildCount, error) {
	rows, err := s.q.ListChildCounts(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing child counts: %w", err)
	}
	counts := make(map[int64]task.ChildCount, len(rows))
	for _, r := range rows {
		if r.ParentID.Valid {
			counts[r.ParentID.Int64] = task.ChildCount{Done: r.Done, Total: r.Total}
		}
	}
	return counts, nil
}

// SessionStatuses returns each task's agent status, keyed by task id —
// what the list row renders so a background session's state is visible
// without opening the task.
//
// A task with a workflow run in a non-terminal state takes the run's
// state, mapped into the session vocabulary (workflow.RunState.
// SessionStatus): a headless run has no tmux pane for the poller to
// classify and its step sessions are 'starting' for most of their life,
// so the run row is the better signal. The one exception is a paused
// run, which yields to the task's latest session status when there is
// one — during a takeover the interactive session's own hooks say more
// than "paused" does — and reads idle only when the task has no session
// at all. A task with only ended runs falls through to its sessions.
//
// The session query returns every session oldest-first and the map
// keeps the last write per task, which is the most recent one. That's
// cheaper to reason about than a correlated MAX() subquery and needs no
// tiebreak rule for two sessions sharing a timestamp, since the ordering
// already falls back to id. Active runs come newest-first, so the first
// run seen per task is the one that wins.
func (s *Store) SessionStatuses(ctx context.Context) (map[int64]task.SessionStatus, error) {
	rows, err := s.q.ListSessionStatuses(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing session statuses: %w", err)
	}
	statuses := make(map[int64]task.SessionStatus, len(rows))
	for _, r := range rows {
		statuses[r.TaskID] = task.SessionStatus(r.Status)
	}

	runs, err := s.q.ListActiveRuns(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing active runs: %w", err)
	}
	fromRun := make(map[int64]bool, len(runs))
	for _, r := range runs {
		if fromRun[r.TaskID] {
			continue // an older active run; the newest already spoke
		}
		st, ok := workflow.RunState(r.State).SessionStatus()
		if !ok {
			continue
		}
		fromRun[r.TaskID] = true
		// A step waiting for a permission to be answered has the run
		// running all the same.
		if r.State == string(workflow.RunRunning) && statuses[r.TaskID] == task.SessionBlocked {
			continue
		}
		if r.State == string(workflow.RunPaused) {
			if _, hasSession := statuses[r.TaskID]; hasSession {
				continue
			}
		}
		statuses[r.TaskID] = st
	}
	return statuses, nil
}

// CountInbox returns the number of tasks awaiting triage.
func (s *Store) CountInbox(ctx context.Context, projectID *int64) (int64, error) {
	n, err := s.q.CountInboxTasks(ctx, projectFilter(projectID))
	if err != nil {
		return 0, fmt.Errorf("counting inbox tasks: %w", err)
	}
	return n, nil
}

// SetState moves a task to a new workflow state. Entering done stamps
// completed_at; entering any other state clears it.
func (s *Store) SetState(ctx context.Context, id int64, st task.State) error {
	if !st.Valid() {
		return fmt.Errorf("unknown state %q", st)
	}
	err := s.q.SetTaskState(ctx, gen.SetTaskStateParams{State: string(st), ID: id})
	if err != nil {
		return fmt.Errorf("setting task %d state to %s: %w", id, st, err)
	}
	return nil
}

// SetProject moves a task, and its whole sub-tree, into a project. The
// sub-tree goes along because a child sitting in a different project from
// its parent is incoherent.
func (s *Store) SetProject(ctx context.Context, taskID, projectID int64) error {
	return s.inTx(ctx, func(q *gen.Queries) error {
		before, err := q.GetTask(ctx, taskID)
		if err != nil {
			return fmt.Errorf("loading task %d: %w", taskID, err)
		}
		// A move to where the task already is writes nothing and logs
		// nothing, mirroring the state trigger's OLD <> NEW guard.
		if before.ProjectID == projectID {
			return nil
		}

		ids, err := subtreeIDs(ctx, q, taskID)
		if err != nil {
			return err
		}
		if err := q.SetTasksProject(ctx, gen.SetTasksProjectParams{
			ProjectID: projectID,
			Ids:       ids,
		}); err != nil {
			return fmt.Errorf("moving task %d to project %d: %w", taskID, projectID, err)
		}

		// Written here rather than by a trigger: the sub-tree moved with
		// the task, and a per-row trigger would log one event per
		// descendant for a single user action. Project *names* are
		// snapshotted, the way task_events snapshots task_title, so the
		// log survives a project being renamed or deleted.
		from, err := projectName(ctx, q, before.ProjectID)
		if err != nil {
			return err
		}
		to, err := projectName(ctx, q, projectID)
		if err != nil {
			return err
		}
		if err := q.CreateTaskEvent(ctx, gen.CreateTaskEventParams{
			TaskID:    taskID,
			TaskTitle: before.Title,
			Kind:      string(task.EventProject),
			OldValue:  sql.NullString{String: from, Valid: true},
			NewValue:  sql.NullString{String: to, Valid: true},
		}); err != nil {
			return fmt.Errorf("logging the move of task %d: %w", taskID, err)
		}
		return nil
	})
}

func projectName(ctx context.Context, q *gen.Queries, id int64) (string, error) {
	p, err := q.GetProject(ctx, id)
	if err != nil {
		return "", fmt.Errorf("loading project %d: %w", id, err)
	}
	return p.Name, nil
}

// SetParent moves a task, and its whole sub-tree, under a new parent; a
// nil parentID promotes it to the top level. The sub-tree follows the
// task's project too: when the new parent sits in a different project,
// every descendant is re-projected in the same transaction, preserving
// the invariant CreateChildTask establishes that a child never sits in a
// different project from its parent.
//
// Cycles are refused here rather than by a constraint: a task cannot
// become its own parent, nor a child of one of its own descendants. The
// check walks subtreeIDs in Go for the same sqlc reason SetProject does.
func (s *Store) SetParent(ctx context.Context, taskID int64, parentID *int64) error {
	return s.inTx(ctx, func(q *gen.Queries) error {
		before, err := q.GetTask(ctx, taskID)
		if err != nil {
			return fmt.Errorf("loading task %d: %w", taskID, err)
		}
		// Same place as before: write nothing and log nothing, mirroring
		// SetProject and the state trigger's OLD <> NEW guard.
		if sameParent(before.ParentID, parentID) {
			return nil
		}

		ids, err := subtreeIDs(ctx, q, taskID)
		if err != nil {
			return err
		}

		var (
			newParent gen.Task
			toLabel   = task.TopLevelLabel
			projectID = before.ProjectID
		)
		if parentID != nil {
			if *parentID == taskID {
				return fmt.Errorf("task %d cannot be its own parent", taskID)
			}
			if slices.Contains(ids, *parentID) {
				return fmt.Errorf("task %d cannot move under its own sub-task %d", taskID, *parentID)
			}
			newParent, err = q.GetTask(ctx, *parentID)
			if err != nil {
				return fmt.Errorf("loading parent task %d: %w", *parentID, err)
			}
			toLabel = newParent.Title
			projectID = newParent.ProjectID
		}

		if err := q.SetTaskParent(ctx, gen.SetTaskParentParams{
			ParentID: toNullInt64(parentID),
			ID:       taskID,
		}); err != nil {
			return fmt.Errorf("moving task %d under %s: %w", taskID, toLabel, err)
		}
		if projectID != before.ProjectID {
			if err := q.SetTasksProject(ctx, gen.SetTasksProjectParams{
				ProjectID: projectID,
				Ids:       ids,
			}); err != nil {
				return fmt.Errorf("moving task %d to project %d: %w", taskID, projectID, err)
			}
		}

		// One event for the one task the user moved, written here for the
		// same reason SetProject writes its own. Parent *titles* are
		// snapshotted so the log reads after either parent is renamed or
		// deleted.
		fromLabel := task.TopLevelLabel
		if before.ParentID.Valid {
			old, err := q.GetTask(ctx, before.ParentID.Int64)
			if err != nil {
				return fmt.Errorf("loading previous parent %d: %w", before.ParentID.Int64, err)
			}
			fromLabel = old.Title
		}
		if err := q.CreateTaskEvent(ctx, gen.CreateTaskEventParams{
			TaskID:    taskID,
			TaskTitle: before.Title,
			Kind:      string(task.EventParent),
			OldValue:  sql.NullString{String: fromLabel, Valid: true},
			NewValue:  sql.NullString{String: toLabel, Valid: true},
		}); err != nil {
			return fmt.Errorf("logging the move of task %d: %w", taskID, err)
		}
		return nil
	})
}

// sameParent reports whether a stored parent and a requested one agree,
// treating NULL and nil as the same "top level".
func sameParent(have sql.NullInt64, want *int64) bool {
	if want == nil {
		return !have.Valid
	}
	return have.Valid && have.Int64 == *want
}

// subtreeIDs collects a task and every descendant, breadth-first. It
// stands in for the recursive CTE sqlc v1.31.1 cannot parse (see
// queries/tasks.sql). The seen set is a cheap guard: SetParent refuses
// the moves that would create a cycle, but this walks database rows,
// and a cycle from any other source would otherwise loop forever.
func subtreeIDs(ctx context.Context, q *gen.Queries, root int64) ([]int64, error) {
	ids := []int64{root}
	seen := map[int64]bool{root: true}
	for i := 0; i < len(ids); i++ {
		kids, err := q.ListChildIDs(ctx, sql.NullInt64{Int64: ids[i], Valid: true})
		if err != nil {
			return nil, fmt.Errorf("listing children of task %d: %w", ids[i], err)
		}
		for _, k := range kids {
			if !seen[k] {
				seen[k] = true
				ids = append(ids, k)
			}
		}
	}
	return ids, nil
}

// SetPriority assigns a priority (1 = highest .. 4) to a task; nil clears it.
func (s *Store) SetPriority(ctx context.Context, id int64, p *int64) error {
	if p != nil && (*p < task.PriorityHighest || *p > task.PriorityLowest) {
		return fmt.Errorf("priority %d out of range %d..%d", *p, task.PriorityHighest, task.PriorityLowest)
	}
	err := s.q.SetTaskPriority(ctx, gen.SetTaskPriorityParams{
		Priority: toNullInt64(p),
		ID:       id,
	})
	if err != nil {
		return fmt.Errorf("setting task %d priority: %w", id, err)
	}
	return nil
}

// SetDue assigns a due date (ISO 8601, validated) to a task; nil clears it.
func (s *Store) SetDue(ctx context.Context, id int64, due *string) error {
	var v *string
	if due != nil {
		d, err := task.NormalizeDate(*due)
		if err != nil {
			return err
		}
		v = &d
	}
	err := s.q.SetTaskDue(ctx, gen.SetTaskDueParams{Due: toNullString(v), ID: id})
	if err != nil {
		return fmt.Errorf("setting task %d due date: %w", id, err)
	}
	return nil
}

// SetTitle renames a task; the new title is trimmed and blanks rejected,
// the same validation capture uses.
func (s *Store) SetTitle(ctx context.Context, id int64, title string) error {
	t, err := task.NormalizeTitle(title)
	if err != nil {
		return err
	}
	if err := s.q.SetTaskTitle(ctx, gen.SetTaskTitleParams{Title: t, ID: id}); err != nil {
		return fmt.Errorf("setting task %d title: %w", id, err)
	}
	return nil
}

// SetBodyIfUnchanged replaces a task's body only if it is still the one
// whose task.BodyVersion is version: false, and nothing written, when it
// has changed since the caller read it. The write is conditional on the
// old body itself, so a change landing between the read and the write is
// caught too. ErrTaskNotFound for an unknown task.
func (s *Store) SetBodyIfUnchanged(ctx context.Context, id int64, body, version string) (bool, error) {
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return false, err
	}
	if task.BodyVersion(t.BodyMD) != version {
		return false, nil
	}
	n, err := s.q.SetTaskBodyIfUnchanged(ctx, gen.SetTaskBodyIfUnchangedParams{Body: body, ID: id, OldBody: t.BodyMD})
	if err != nil {
		return false, fmt.Errorf("setting task %d body: %w", id, err)
	}
	return n > 0, nil
}

// SetBody replaces a task's markdown body.
func (s *Store) SetBody(ctx context.Context, id int64, body string) error {
	if err := s.q.SetTaskBody(ctx, gen.SetTaskBodyParams{BodyMd: body, ID: id}); err != nil {
		return fmt.Errorf("setting task %d body: %w", id, err)
	}
	return nil
}

// AppendBody adds text to the end of a task's markdown body as a new
// paragraph: an empty body simply becomes text, otherwise a blank line
// separates the existing body from it. Empty or whitespace-only text is
// a no-op so callers can't leave stray blank lines behind.
func (s *Store) AppendBody(ctx context.Context, id int64, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	if err := s.q.AppendTaskBody(ctx, gen.AppendTaskBodyParams{Text: text, ID: id}); err != nil {
		return fmt.Errorf("appending to task %d body: %w", id, err)
	}
	return nil
}

// DeleteTask removes a task. Its sub-tasks cascade away with it (the
// parent_id foreign key is ON DELETE CASCADE), and so do their sessions,
// whose transcripts are deleted too.
func (s *Store) DeleteTask(ctx context.Context, id int64) error {
	before, err := s.TranscriptNames(ctx)
	if err != nil {
		return fmt.Errorf("deleting task %d: %w", id, err)
	}
	if err := s.q.DeleteTask(ctx, id); err != nil {
		return fmt.Errorf("deleting task %d: %w", id, err)
	}
	after, err := s.TranscriptNames(ctx)
	if err != nil {
		return fmt.Errorf("deleting the transcripts of task %d: %w", id, err)
	}
	for name := range before {
		if after[name] {
			continue
		}
		if err := transcript.Remove(s.path, name); err != nil {
			return fmt.Errorf("deleting a transcript of task %d: %w", id, err)
		}
	}
	return nil
}

// AddLogEntry captures a standup note, optionally attached to a task.
func (s *Store) AddLogEntry(ctx context.Context, taskID *int64, body string) (task.LogEntry, error) {
	b, err := task.NormalizeNote(body)
	if err != nil {
		return task.LogEntry{}, err
	}
	row, err := s.q.CreateLogEntry(ctx, gen.CreateLogEntryParams{
		TaskID: toNullInt64(taskID),
		Body:   b,
	})
	if err != nil {
		return task.LogEntry{}, fmt.Errorf("inserting log entry: %w", err)
	}
	return logToDomain(row)
}

// ListTaskLog returns every note attached to a task, newest first —
// the per-task history the detail pane shows.
func (s *Store) ListTaskLog(ctx context.Context, taskID int64) ([]task.LogEntry, error) {
	rows, err := s.q.ListLogEntriesForTask(ctx, sql.NullInt64{Int64: taskID, Valid: true})
	if err != nil {
		return nil, fmt.Errorf("listing log for task %d: %w", taskID, err)
	}
	notes := make([]task.LogEntry, 0, len(rows))
	for _, row := range rows {
		n, err := logToDomain(row)
		if err != nil {
			return nil, err
		}
		notes = append(notes, n)
	}
	return notes, nil
}

// ListLogEntries returns the standup notes captured in [from, to],
// oldest first. Bounds convert like ListEvents.
func (s *Store) ListLogEntries(ctx context.Context, from, to time.Time) ([]task.LogEntry, error) {
	rows, err := s.q.ListLogEntriesBetween(ctx, gen.ListLogEntriesBetweenParams{
		StartAt: from.UTC().Format(sqliteTimeLayout),
		EndAt:   to.UTC().Format(sqliteTimeLayout),
	})
	if err != nil {
		return nil, fmt.Errorf("listing log entries: %w", err)
	}
	notes := make([]task.LogEntry, 0, len(rows))
	for _, row := range rows {
		n, err := logToDomain(gen.LogEntry{
			ID: row.ID, TaskID: row.TaskID, Body: row.Body, CreatedAt: row.CreatedAt,
		})
		if err != nil {
			return nil, err
		}
		n.TaskTitle = row.TaskTitle
		notes = append(notes, n)
	}
	return notes, nil
}

// ListEvents returns the activity-log events recorded in [from, to],
// oldest first. Bounds are converted to the UTC layout the DB stores;
// the end is inclusive because timestamps have second granularity and
// an event written in the same second as the query must not be lost.
func (s *Store) ListEvents(ctx context.Context, from, to time.Time) ([]task.Event, error) {
	rows, err := s.q.ListEventsBetween(ctx, gen.ListEventsBetweenParams{
		StartAt: from.UTC().Format(sqliteTimeLayout),
		EndAt:   to.UTC().Format(sqliteTimeLayout),
	})
	if err != nil {
		return nil, fmt.Errorf("listing events: %w", err)
	}
	events := make([]task.Event, 0, len(rows))
	for _, row := range rows {
		ev, err := eventToDomain(row)
		if err != nil {
			return nil, err
		}
		events = append(events, ev)
	}
	return events, nil
}

// CreateSession records a Claude Code session about to be launched against
// a task: the pinned external session id, the directory it will run in,
// and the task's title snapshotted as the label. tmuxSession is the
// wrapping tmux session's name, or "" when the session isn't launched
// under tmux (see task.Session).
//
// It is called right before the terminal handoff, not after it returns,
// so the row exists for the session's own hooks to find from its very
// first turn. The row starts with status 'starting' and a non-zero
// StatusUpdatedAt; a launch that then fails is expected to take the row
// back with DeleteSession.
func (s *Store) CreateSession(ctx context.Context, taskID int64, externalID, cwd, label, tmuxSession string) (task.Session, error) {
	row, err := s.q.CreateSession(ctx, gen.CreateSessionParams{
		TaskID: taskID, ExternalID: externalID, Cwd: cwd, Label: label, TmuxSession: tmuxSession,
		// An ordinary session belongs to no workflow step; see
		// CreateStepRunSession for the one that does.
		WorkflowStepRunID: sql.NullInt64{},
	})
	if err != nil {
		return task.Session{}, fmt.Errorf("inserting session for task %d: %w", taskID, err)
	}
	return sessionToDomain(row)
}

// CreateHostedSession writes the starting row for a session another
// program hosts (task.Session.Host), labelled with the task's title as
// CreateSession's callers do. The host writes it before starting claude,
// for the same reason: the session's hooks find it from the first turn.
func (s *Store) CreateHostedSession(ctx context.Context, taskID int64, externalID, cwd, label, host string) (task.Session, error) {
	row, err := s.q.CreateHostedSession(ctx, gen.CreateHostedSessionParams{
		TaskID: taskID, ExternalID: externalID, Cwd: cwd, Label: label, Host: host,
	})
	if err != nil {
		return task.Session{}, fmt.Errorf("inserting hosted session for task %d: %w", taskID, err)
	}
	return sessionToDomain(row)
}

// SessionByExternalID returns the session with claude session id
// externalID, or task.ErrSessionNotFound.
func (s *Store) SessionByExternalID(ctx context.Context, externalID string) (task.Session, error) {
	row, err := s.q.GetSessionByExternalID(ctx, externalID)
	if errors.Is(err, sql.ErrNoRows) {
		return task.Session{}, task.ErrSessionNotFound
	}
	if err != nil {
		return task.Session{}, fmt.Errorf("reading session %s: %w", externalID, err)
	}
	return sessionToDomain(row)
}

// DeleteHostedStartingSession takes back the row CreateHostedSession
// wrote when the host could not start the session. Reports whether a row
// went: only a hosted row still 'starting' is removed, never a session
// that has reported anything or one tend launched.
func (s *Store) DeleteHostedStartingSession(ctx context.Context, externalID string) (bool, error) {
	n, err := s.q.DeleteHostedStartingSession(ctx, externalID)
	if err != nil {
		return false, fmt.Errorf("deleting hosted session %s: %w", externalID, err)
	}
	return n > 0, nil
}

// DeleteSession removes a session row, for the one case a row should not
// outlive the moment it was written: a launch whose handoff failed (a
// non-zero exit, a tmux that would not start) never became a session, and
// the row CreateSession wrote ahead of it would otherwise read as one.
// Deleting an id that is already gone is not an error.
func (s *Store) DeleteSession(ctx context.Context, id int64) error {
	if err := s.q.DeleteSession(ctx, id); err != nil {
		return fmt.Errorf("deleting session %d: %w", id, err)
	}
	return nil
}

// ListSessionsForTask returns a task's sessions, most recently active
// first — the resume picker's source list.
func (s *Store) ListSessionsForTask(ctx context.Context, taskID int64) ([]task.Session, error) {
	rows, err := s.q.ListSessionsForTask(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("listing sessions for task %d: %w", taskID, err)
	}
	sessions := make([]task.Session, 0, len(rows))
	for _, row := range rows {
		sess, err := sessionToDomain(row)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, sess)
	}
	return sessions, nil
}

// ListSessionsForProject returns every session on every task in a project,
// most recently active first, each with its task's title and state — the
// agents view's list. A nil projectID means all projects (the projects
// column's All row), the same convention ListLive uses.
func (s *Store) ListSessionsForProject(ctx context.Context, projectID *int64) ([]task.TaskSession, error) {
	rows, err := s.q.ListSessionsForProject(ctx, projectFilter(projectID))
	if err != nil {
		return nil, fmt.Errorf("listing sessions for project: %w", err)
	}
	sessions := make([]task.TaskSession, 0, len(rows))
	for _, row := range rows {
		sess, err := sessionToDomain(row.AgentSession)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, task.TaskSession{
			Session: sess, TaskTitle: row.TaskTitle, TaskState: task.State(row.TaskState),
		})
	}
	return sessions, nil
}

// TouchSession bumps a session's last-active timestamp after a resume.
func (s *Store) TouchSession(ctx context.Context, id int64) error {
	if err := s.q.TouchSession(ctx, id); err != nil {
		return fmt.Errorf("touching session %d: %w", id, err)
	}
	return nil
}

// UpdateSessionLabel replaces a session's label with a short description
// of what it actually did, derived from the post-session recap call —
// the auto-naming fix for the static task-title snapshot not
// distinguishing sessions on the same task. Keyed by external_id rather
// than the row id: it's the identifier
// recapSessionCmd already has in hand for both a freshly launched
// session and a resumed one alike.
func (s *Store) UpdateSessionLabel(ctx context.Context, externalID, label string) error {
	if err := s.q.UpdateSessionLabel(ctx, gen.UpdateSessionLabelParams{ExternalID: externalID, Label: label}); err != nil {
		return fmt.Errorf("updating session label for %s: %w", externalID, err)
	}
	return nil
}

// SetSessionNeedsRecap flags a session as still owing a recap, set when
// a session is backgrounded rather than exited so the recap call is
// deliberately skipped while it's live. Keyed by external_id for the
// same reason UpdateSessionLabel is: it's what the TUI has in hand on
// both the launch and resume paths. The SessionEnd hook drains the flag
// once the session is really over.
func (s *Store) SetSessionNeedsRecap(ctx context.Context, externalID string, needs bool) error {
	var v int64
	if needs {
		v = 1
	}
	if err := s.q.SetSessionNeedsRecap(ctx, gen.SetSessionNeedsRecapParams{ExternalID: externalID, NeedsRecap: v}); err != nil {
		return fmt.Errorf("setting needs_recap for %s: %w", externalID, err)
	}
	return nil
}

// SetSessionStatus records what a session's Claude Code hooks last
// reported about it, keyed by external_id — the id the hook payload
// carries as session_id, which is what makes the correlation a lookup
// rather than a join.
//
// A session id with no row is not an error. Rows are written at launch
// (CreateSession), so a running session's hooks normally do match one,
// but a hook can still fire for a session tend has no row for — a launch
// that failed and had its row deleted, or a claude started outside tend
// with tend's settings on hand. The UPDATE affects zero rows and that's
// the whole story.
//
// last_active_at is bumped alongside the status because a hook event is
// genuine activity — it keeps the resume picker's newest-first ordering
// honest for a session that's been running in the background.
func (s *Store) SetSessionStatus(ctx context.Context, externalID string, status task.SessionStatus) error {
	err := s.q.SetSessionStatus(ctx, gen.SetSessionStatusParams{
		Status: string(status), ExternalID: externalID,
	})
	if err != nil {
		return fmt.Errorf("setting status for session %s: %w", externalID, err)
	}
	return nil
}

// ListSessionsNeedingRecap returns every session still owing a recap:
// one that was backgrounded rather than exited, so the recap call was
// deliberately skipped while it was live.
//
// Deliberately not filtered to status = 'ended'. A host that dies takes
// its tmux server and its chance to fire SessionEnd with it, and such a
// session would be stranded forever by a status filter. The caller
// decides liveness with `tmux has-session`, which is authoritative in
// every case — including /clear, which fires SessionEnd while the
// process keeps running.
func (s *Store) ListSessionsNeedingRecap(ctx context.Context) ([]task.Session, error) {
	rows, err := s.q.ListSessionsNeedingRecap(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing sessions needing recap: %w", err)
	}
	sessions := make([]task.Session, 0, len(rows))
	for _, row := range rows {
		sess, err := sessionToDomain(row)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, sess)
	}
	return sessions, nil
}

// SessionsWithTmux returns every session tend could plausibly still poll
// for pane-based status: launched under tmux at all, and not already
// known to have ended — a session already reporting ended has nothing
// left to poll.
func (s *Store) SessionsWithTmux(ctx context.Context) ([]task.Session, error) {
	rows, err := s.q.ListSessionsWithTmux(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing sessions with tmux: %w", err)
	}
	sessions := make([]task.Session, 0, len(rows))
	for _, row := range rows {
		sess, err := sessionToDomain(row)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, sess)
	}
	return sessions, nil
}

// ClaimSessionRecap atomically takes ownership of a session's owed
// recap, reporting whether this caller is the one that got it. The
// UPDATE clears needs_recap only if it was still set, so of two tend
// instances draining the same debt concurrently exactly one sees true
// and fires the (expensive, and side-effecting) recap call.
//
// Claiming before running the recap rather than after means a recap that
// then fails loses the debt. That's the intended trade: it bounds the
// work to one attempt instead of retrying forever, consistent with the
// existing convention that a lost automatic recap isn't something the
// user can act on.
func (s *Store) ClaimSessionRecap(ctx context.Context, externalID string) (bool, error) {
	n, err := s.q.ClaimSessionRecap(ctx, externalID)
	if err != nil {
		return false, fmt.Errorf("claiming recap for session %s: %w", externalID, err)
	}
	return n > 0, nil
}

// SetSessionWorkingIfUnchanged writes 'working' for section 8.3's
// capture-pane poller, but only if no hook has updated the session's
// status since prevStatusUpdatedAt — the value the caller read from the
// row right before it captured the pane. A hook (Stop/Notification/
// SessionEnd) landing in between moves status_updated_at first, so the
// underlying CAS UPDATE affects zero rows and the hook's authoritative
// status is left standing; the poller's guess never overwrites it.
//
// A zero prevStatusUpdatedAt means the caller observed the column as
// NULL — a session no hook has ever touched — matched here against SQL
// NULL via IS rather than a sentinel string.
//
// Reports whether the write took effect. false is not an error: it means
// the race was correctly lost to fresher, authoritative data, which is
// the whole point of the compare-and-swap.
func (s *Store) SetSessionWorkingIfUnchanged(ctx context.Context, externalID string, prevStatusUpdatedAt time.Time) (bool, error) {
	n, err := s.q.SetSessionWorkingIfUnchanged(ctx, gen.SetSessionWorkingIfUnchangedParams{
		ExternalID:      externalID,
		StatusUpdatedAt: statusUpdatedAtParam(prevStatusUpdatedAt),
	})
	if err != nil {
		return false, fmt.Errorf("setting working status for session %s: %w", externalID, err)
	}
	return n > 0, nil
}

// SetSessionIdleIfUnchanged takes a session back from 'working' to 'idle',
// the other half of the poller's CAS pair alongside
// SetSessionWorkingIfUnchanged. Without this, a 'working' status the
// poller wrote — whether from a genuine race against a Stop hook's own
// write, or one trailing frame of stale chrome — has no way back down
// until the *next* hook fires, which can be an arbitrarily long wait;
// the caller only invokes this once it has already read status =
// 'working' itself, so this closes that gap by re-checking on every
// tick that still sees no working chrome.
//
// Same compare-and-swap contract as SetSessionWorkingIfUnchanged: a hook
// (Stop/Notification/SessionEnd) landing between the caller's read and
// this write moves status_updated_at first, so the underlying UPDATE
// affects zero rows and the hook's own status — idle, blocked, ended,
// whatever it set — is left standing untouched.
func (s *Store) SetSessionIdleIfUnchanged(ctx context.Context, externalID string, prevStatusUpdatedAt time.Time) (bool, error) {
	n, err := s.q.SetSessionIdleIfUnchanged(ctx, gen.SetSessionIdleIfUnchangedParams{
		ExternalID:      externalID,
		StatusUpdatedAt: statusUpdatedAtParam(prevStatusUpdatedAt),
	})
	if err != nil {
		return false, fmt.Errorf("setting idle status for session %s: %w", externalID, err)
	}
	return n > 0, nil
}

// SetSessionEndedIfUnchanged writes 'ended' for a session the poller has
// found gone via `tmux has-session` — the SessionEnd hook's replacement
// when the host died before it could fire one. Same compare-and-swap
// contract as SetSessionWorkingIfUnchanged/SetSessionIdleIfUnchanged: a
// hook landing between the caller's liveness check and this write moves
// status_updated_at first, so the underlying UPDATE affects zero rows
// and the hook's own status is left standing.
func (s *Store) SetSessionEndedIfUnchanged(ctx context.Context, externalID string, prevStatusUpdatedAt time.Time) (bool, error) {
	n, err := s.q.SetSessionEndedIfUnchanged(ctx, gen.SetSessionEndedIfUnchangedParams{
		ExternalID:      externalID,
		StatusUpdatedAt: statusUpdatedAtParam(prevStatusUpdatedAt),
	})
	if err != nil {
		return false, fmt.Errorf("setting ended status for session %s: %w", externalID, err)
	}
	return n > 0, nil
}

// statusUpdatedAtParam converts a Session.StatusUpdatedAt value back into
// the SQL parameter form the poller's CAS queries compare against. A zero
// time means the caller observed the column as NULL — a session no hook
// has ever touched — matched against SQL NULL via IS rather than a
// sentinel string.
func statusUpdatedAtParam(t time.Time) sql.NullString {
	if t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: t.UTC().Format(statusTimeLayout), Valid: true}
}

// GetTask loads a single task by id.
func (s *Store) GetTask(ctx context.Context, id int64) (task.Task, error) {
	row, err := s.q.GetTask(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return task.Task{}, fmt.Errorf("loading task %d: %w", id, task.ErrTaskNotFound)
	}
	if err != nil {
		return task.Task{}, fmt.Errorf("loading task %d: %w", id, err)
	}
	return toDomain(row)
}

func toDomainSlice(rows []gen.Task) ([]task.Task, error) {
	tasks := make([]task.Task, 0, len(rows))
	for _, row := range rows {
		t, err := toDomain(row)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, nil
}

func toDomain(row gen.Task) (task.Task, error) {
	created, err := parseTime(row.CreatedAt)
	if err != nil {
		return task.Task{}, fmt.Errorf("task %d created_at: %w", row.ID, err)
	}
	updated, err := parseTime(row.UpdatedAt)
	if err != nil {
		return task.Task{}, fmt.Errorf("task %d updated_at: %w", row.ID, err)
	}
	var completed *time.Time
	if row.CompletedAt.Valid {
		c, err := parseTime(row.CompletedAt.String)
		if err != nil {
			return task.Task{}, fmt.Errorf("task %d completed_at: %w", row.ID, err)
		}
		completed = &c
	}
	return task.Task{
		ID:          row.ID,
		Title:       row.Title,
		BodyMD:      row.BodyMd,
		State:       task.State(row.State),
		ParentID:    nullInt64(row.ParentID),
		ProjectID:   row.ProjectID,
		Priority:    nullInt64(row.Priority),
		Due:         nullString(row.Due),
		SnoozeUntil: nullString(row.SnoozeUntil),
		CreatedAt:   created,
		UpdatedAt:   updated,
		CompletedAt: completed,
	}, nil
}

func logToDomain(row gen.LogEntry) (task.LogEntry, error) {
	created, err := parseTime(row.CreatedAt)
	if err != nil {
		return task.LogEntry{}, fmt.Errorf("log entry %d created_at: %w", row.ID, err)
	}
	return task.LogEntry{
		ID:        row.ID,
		TaskID:    nullInt64(row.TaskID),
		Body:      row.Body,
		CreatedAt: created,
	}, nil
}

func sessionToDomain(row gen.AgentSession) (task.Session, error) {
	started, err := parseTime(row.StartedAt)
	if err != nil {
		return task.Session{}, fmt.Errorf("session %d started_at: %w", row.ID, err)
	}
	lastActive, err := parseTime(row.LastActiveAt)
	if err != nil {
		return task.Session{}, fmt.Errorf("session %d last_active_at: %w", row.ID, err)
	}
	// status_updated_at is nullable and, unlike started_at/last_active_at,
	// an unparseable value is not worth failing the whole read over: it's
	// a display timestamp on a cached observation, so a bad one degrades
	// to the zero time (see task.SessionStatus).
	var statusUpdated time.Time
	if row.StatusUpdatedAt.Valid {
		statusUpdated, _ = parseStatusTime(row.StatusUpdatedAt.String)
	}
	return task.Session{
		ID:              row.ID,
		TaskID:          row.TaskID,
		ExternalID:      row.ExternalID,
		Cwd:             row.Cwd,
		Label:           row.Label,
		TmuxSession:     row.TmuxSession,
		Host:            row.Host,
		NeedsRecap:      row.NeedsRecap != 0,
		Status:          task.SessionStatus(row.Status),
		StatusUpdatedAt: statusUpdated,
		StartedAt:       started,
		LastActiveAt:    lastActive,
		StepRunID:       nullInt64(row.WorkflowStepRunID),
		Agent:           row.Agent,
		Model:           row.Model,
		Mode:            row.Mode,
		StartedBy:       row.StartedBy,
		Holder:          row.Holder,
		LogOffset:       row.LogOffset,
		Error:           row.Error,
		Prompted:        row.Prompted != 0,
		Unrecapped:      row.Unrecapped != 0,
		Ending:          row.Ending != 0,
	}, nil
}

func eventToDomain(row gen.TaskEvent) (task.Event, error) {
	created, err := parseTime(row.CreatedAt)
	if err != nil {
		return task.Event{}, fmt.Errorf("event %d created_at: %w", row.ID, err)
	}
	return task.Event{
		ID:        row.ID,
		TaskID:    row.TaskID,
		TaskTitle: row.TaskTitle,
		Kind:      task.EventKind(row.Kind),
		Old:       nullString(row.OldValue),
		New:       nullString(row.NewValue),
		CreatedAt: created,
	}, nil
}

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(sqliteTimeLayout, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing %q: %w", s, err)
	}
	return t, nil
}

// parseStatusTime parses agent_sessions.status_updated_at, written in
// statusTimeLayout's millisecond precision rather than sqliteTimeLayout's
// whole seconds (see statusTimeLayout).
func parseStatusTime(s string) (time.Time, error) {
	t, err := time.Parse(statusTimeLayout, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing %q: %w", s, err)
	}
	return t, nil
}

func toNullString(v *string) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *v, Valid: true}
}

func nullString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	return &v.String
}

func toNullInt64(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

func nullInt64(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}
