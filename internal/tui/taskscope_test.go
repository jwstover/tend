package tui

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/task"
)

// scopedStore holds one inbox task in each of two projects.
func scopedStore(t *testing.T) (s *store.Store, alpha, beta task.Project) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "tend.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	resetDaemon(t, s)
	resetSessions(s)
	for _, p := range []*task.Project{&alpha, &beta} {
		name := "alpha"
		if p == &beta {
			name = "beta"
		}
		if *p, err = s.CreateProject(ctx, name); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddTaskIn(ctx, p.ID, "in "+name); err != nil {
			t.Fatal(err)
		}
	}
	return s, alpha, beta
}

func unstartedApp(s *store.Store) app {
	a := newApp(context.Background(), s, "")
	staticCursors(&a)
	return a
}

func wantTasks(t *testing.T, m tea.Model, want ...string) {
	t.Helper()
	a := m.(app)
	var got []string
	for _, tk := range a.tasks {
		got = append(got, tk.Title)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("tasks = %q, want %q", got, want)
	}
	if a.inboxCount != int64(len(want)) {
		t.Errorf("inbox count = %d, want %d", a.inboxCount, len(want))
	}
}

func TestStartupLoadsOnlyTheStoredProject(t *testing.T) {
	s, alpha, _ := scopedStore(t)
	if err := s.SetActiveProject(context.Background(), alpha.ID); err != nil {
		t.Fatal(err)
	}
	a := unstartedApp(s)
	// Nothing may query tasks before the selection is restored.
	for _, msg := range collect(a.Init()) {
		if _, ok := msg.(tasksLoadedMsg); ok {
			t.Error("Init loaded tasks before the project was known")
		}
	}
	m := drive(t, a, a.Init()())
	wantTasks(t, m, "in alpha")
	if !m.(app).loaded {
		t.Error("still on the loading frame")
	}
}

func TestStartupWithDefaultProjectShowsAll(t *testing.T) {
	s, _, _ := scopedStore(t)
	a := unstartedApp(s)
	m := drive(t, a, a.Init()())
	wantTasks(t, m, "in alpha", "in beta")
	if m.(app).projectFilter != nil {
		t.Error("the default project should open on All")
	}
}

// An unscoped load issued before the selection was restored lands last.
func TestLateUnscopedLoadIsDropped(t *testing.T) {
	s, alpha, _ := scopedStore(t)
	if err := s.SetActiveProject(context.Background(), alpha.ID); err != nil {
		t.Fatal(err)
	}
	a := unstartedApp(s)
	late := a.loadTasks(modeList)()

	m := drive(t, a, a.loadProjects()())
	wantTasks(t, m, "in alpha")
	m = drive(t, m, late)
	wantTasks(t, m, "in alpha")
	if f := m.(app).projectFilter; f == nil || *f != alpha.ID {
		t.Errorf("project filter = %v, want #%d", f, alpha.ID)
	}
}

// The same load landing first must not end the loading frame on nothing.
func TestStaleLoadKeepsTheLoadingFrame(t *testing.T) {
	s, alpha, _ := scopedStore(t)
	if err := s.SetActiveProject(context.Background(), alpha.ID); err != nil {
		t.Fatal(err)
	}
	a := unstartedApp(s)
	late := a.loadTasks(modeList)()
	m, scoped := a.Update(a.loadProjects()())
	m, _ = m.Update(late)
	if m.(app).loaded {
		t.Error("a dropped load ended the loading frame")
	}
	for _, msg := range collect(scoped) {
		m = drive(t, m, msg)
	}
	wantTasks(t, m, "in alpha")
}

func TestLateLoadAfterScopeChangeIsDropped(t *testing.T) {
	s, _, _ := scopedStore(t)
	a := unstartedApp(s)
	m := drive(t, a, a.Init()())
	m = drive(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m = focusProjectRow(t, m, "alpha")
	late := m.(app).loadTasks(modeList)()
	m = drive(t, m, keyPress('j'))
	wantTasks(t, m, "in beta")
	m = drive(t, m, late)
	wantTasks(t, m, "in beta")

	// Same project, but asked for before completed tasks were shown.
	done := m.(app).tasks[0]
	if err := s.SetState(context.Background(), done.ID, task.StateDone); err != nil {
		t.Fatal(err)
	}
	late = m.(app).loadTasks(modeList)()
	b := m.(app)
	b.showCompleted = true
	m = drive(t, b, b.loadTasks(modeList)())
	m = drive(t, m, late)
	if got := m.(app).tasks; len(got) != 1 {
		t.Errorf("%d tasks, want the completed one still shown", len(got))
	}
}

// A projects reload repoints the filter at the same project; a load issued
// before it is still good.
func TestLoadForTheSameProjectSurvivesAProjectsReload(t *testing.T) {
	s, alpha, _ := scopedStore(t)
	ctx := context.Background()
	if err := s.SetActiveProject(ctx, alpha.ID); err != nil {
		t.Fatal(err)
	}
	a := unstartedApp(s)
	m := drive(t, a, a.Init()())
	if _, err := s.AddTaskIn(ctx, alpha.ID, "more alpha"); err != nil {
		t.Fatal(err)
	}
	fresh := m.(app).loadTasks(modeList)()
	m, _ = m.Update(m.(app).loadProjects()())
	m = drive(t, m, fresh)
	wantTasks(t, m, "in alpha", "more alpha")
}

// A dropped load still settles, so a live update waiting behind it runs.
func TestDroppedLoadRunsTheDeferredReload(t *testing.T) {
	s, _, _ := scopedStore(t)
	a := unstartedApp(s)
	late := a.loadTasks(modeList)()
	m := drive(t, a, a.Init()())
	m = drive(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m = focusProjectRow(t, m, "alpha")
	b := m.(app)
	b.liveReloadInFlight, b.liveReloadDeferred = true, true
	m, cmd := b.Update(late)
	if cmd == nil || m.(app).liveReloadDeferred {
		t.Fatal("the deferred reload was not issued")
	}
	for _, msg := range collect(cmd) {
		m = drive(t, m, msg)
	}
	if m.(app).liveReloadInFlight {
		t.Error("live reload stuck in flight")
	}
	wantTasks(t, m, "in alpha")
}

// `tend --project beta` while alpha is the stored project.
func TestStartupProjectOverridesTheStoredOne(t *testing.T) {
	s, alpha, beta := scopedStore(t)
	ctx := context.Background()
	if err := s.SetActiveProject(ctx, alpha.ID); err != nil {
		t.Fatal(err)
	}
	a := unstartedApp(s)
	a.startProject = &beta.ID
	m := drive(t, a, a.Init()())
	wantTasks(t, m, "in beta")
	if p, ok := m.(app).selectedProject(); !ok || p.ID != beta.ID {
		t.Errorf("selected %q, want beta", p.Name)
	}
	if got, err := s.ActiveProjectID(ctx); err != nil || got != alpha.ID {
		t.Errorf("stored project = #%d, %v; want it left at #%d", got, err, alpha.ID)
	}

	// It is where the TUI opens, not a pin: a later reload keeps whatever
	// has been selected since.
	m = drive(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m = focusProjectRow(t, m, "alpha")
	m = drive(t, m, m.(app).loadProjects()())
	wantTasks(t, m, "in alpha")
}

// Unsorted opens on All when it is merely the stored default, but not when
// it was asked for.
func TestStartupProjectUnsortedIsNotAll(t *testing.T) {
	s, _, _ := scopedStore(t)
	if _, err := s.AddTask(context.Background(), "loose"); err != nil {
		t.Fatal(err)
	}
	id := int64(task.DefaultProjectID)
	a := unstartedApp(s)
	a.startProject = &id
	wantTasks(t, drive(t, a, a.Init()()), "loose")
}

func TestStartupProjectCanBeArchived(t *testing.T) {
	s, _, beta := scopedStore(t)
	if err := s.SetProjectArchived(context.Background(), beta.ID, true); err != nil {
		t.Fatal(err)
	}
	a := unstartedApp(s)
	a.startProject = &beta.ID
	m := drive(t, a, a.Init()())
	wantTasks(t, m, "in beta")
	if p, ok := m.(app).selectedProject(); !ok || p.ID != beta.ID {
		t.Errorf("selected %q, want the archived beta", p.Name)
	}
}
