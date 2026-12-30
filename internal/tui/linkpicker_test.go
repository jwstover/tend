package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/vcs"
)

// fakeVCS answers from maps, so the picker is tested without git.
type fakeVCS struct {
	branches map[string][]vcs.Branch // by repo
	err      error
}

func (f *fakeVCS) IsGitButler(context.Context, string) bool { return false }
func (f *fakeVCS) Branches(_ context.Context, repo string) ([]vcs.Branch, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.branches[repo], nil
}
func (f *fakeVCS) BranchExists(_ context.Context, repo, branch string) bool {
	for _, b := range f.branches[repo] {
		if b.Name == branch {
			return true
		}
	}
	return false
}
func (f *fakeVCS) Base(context.Context, string, string) (string, error) { return "", nil }
func (f *fakeVCS) CommittedDiff(context.Context, string, string) (vcs.Diff, error) {
	return vcs.Diff{}, nil
}
func (f *fakeVCS) UncommittedDiff(context.Context, string, string) (vcs.Diff, error) {
	return vcs.Diff{}, nil
}

const testRepo = "/work/repo"

// linkApp opens the picker on one task whose project cwd is testRepo.
func linkApp(t *testing.T, f *fakeVCS) (tea.Model, *store.Store, task.Task) {
	t.Helper()
	ctx := context.Background()
	m, s := newTestApp(t)
	tk, err := s.AddTask(ctx, "link me")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetProjectCwd(ctx, task.DefaultProjectID, testRepo); err != nil {
		t.Fatal(err)
	}
	a := m.(app)
	a.vcs = f
	m = drive(t, a, refreshMsg{})
	return m, s, tk
}

func openLink(t *testing.T, m tea.Model) tea.Model {
	t.Helper()
	m = drive(t, m, keyPress('L'))
	if !m.(app).lp.open {
		t.Fatalf("picker did not open; status %q", m.(app).status.text)
	}
	return m
}

func rowNames(m tea.Model) []string {
	var out []string
	for _, r := range m.(app).lp.matches() {
		out = append(out, r.name)
	}
	return out
}

func TestLinkPickerListsAndToggles(t *testing.T) {
	ctx := context.Background()
	f := &fakeVCS{}
	m, s, tk := linkApp(t, f)
	hint := fmt.Sprintf("task-%d-work", tk.ID)
	f.branches = map[string][]vcs.Branch{testRepo: {
		{Name: "alpha", Commits: 2}, {Name: hint, Commits: 1, Uncommitted: true}, {Name: "beta"},
	}}
	m = openLink(t, m)
	if got := strings.Join(rowNames(m), ","); got != hint+",alpha,beta" { // hinted branch sorts first
		t.Fatalf("rows = %s", got)
	}
	if !strings.Contains(m.View().Content, "uncommitted") {
		t.Error("view lacks the uncommitted marker")
	}

	// Digit 2 links alpha; the picker stays open.
	m = drive(t, m, keyPress('2'))
	links, _ := s.TaskBranches(ctx, tk.ID)
	if len(links) != 1 || links[0].Branch != "alpha" || links[0].RepoPath != testRepo {
		t.Fatalf("links = %+v", links)
	}
	if !m.(app).lp.open {
		t.Error("picker closed after toggle")
	}
	// Enter on the first (hinted) row links it too; the picker stays open.
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if links, _ = s.TaskBranches(ctx, tk.ID); len(links) != 2 {
		t.Fatalf("enter should link the first row: %+v", links)
	}
	// Enter again unlinks it.
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if links, _ = s.TaskBranches(ctx, tk.ID); len(links) != 1 {
		t.Fatalf("second enter should unlink: %+v", links)
	}
	if !m.(app).lp.open {
		t.Error("picker closed")
	}
}

func TestLinkPickerFuzzyFilter(t *testing.T) {
	f := &fakeVCS{branches: map[string][]vcs.Branch{testRepo: {{Name: "feature/login"}, {Name: "fix-lint"}, {Name: "main"}}}}
	m, _, _ := linkApp(t, f)
	m = openLink(t, m)
	for _, r := range "flg" {
		m = drive(t, m, keyPress(r))
	}
	if got := strings.Join(rowNames(m), ","); got != "feature/login" {
		t.Errorf("fuzzy rows = %q", got)
	}
}

func TestLinkPickerMissingAndRelink(t *testing.T) {
	ctx := context.Background()
	f := &fakeVCS{branches: map[string][]vcs.Branch{testRepo: {{Name: "new-name"}}}}
	m, s, tk := linkApp(t, f)
	if _, err := s.LinkBranch(ctx, tk.ID, testRepo, "old-name"); err != nil {
		t.Fatal(err)
	}
	m = openLink(t, m)
	rows := m.(app).lp.matches()
	if len(rows) != 2 || rows[0].name != "old-name" || !rows[0].missing || !rows[0].linked {
		t.Fatalf("rows = %+v", rows)
	}
	if !strings.Contains(m.View().Content, "missing") {
		t.Error("view lacks the missing marker")
	}
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.(app).lp.relinkID == 0 || !strings.Contains(m.(app).status.text, "re-link") {
		t.Fatalf("not in relink mode; status %q", m.(app).status.text)
	}
	m = drive(t, m, keyPress('2')) // new-name
	links, _ := s.TaskBranches(ctx, tk.ID)
	if len(links) != 1 || links[0].Branch != "new-name" {
		t.Fatalf("links after relink = %+v", links)
	}
	if r := m.(app).lp.matches(); r[0].name != "new-name" || r[0].missing || !r[0].linked {
		t.Errorf("rows after relink = %+v", r)
	}
}

// longLinkApp opens the picker on 24 branches over three repos, plus one
// missing link in the first, on a terminal of the given height. The names end
// in "on" or "oxn" in turn, so filtering by "on" lists every repo twice: its
// substring hits, then its fuzzy ones.
func longLinkApp(t *testing.T, height int) (tea.Model, *store.Store, task.Task) {
	t.Helper()
	ctx := context.Background()
	f := &fakeVCS{branches: map[string][]vcs.Branch{}}
	m, s, tk := linkApp(t, f)
	for _, repo := range []string{testRepo, "/work/two", "/work/three"} {
		for i := range 8 {
			f.branches[repo] = append(f.branches[repo], vcs.Branch{
				Name: fmt.Sprintf("%s-%c-%s", repo[6:], 'a'+i, []string{"on", "oxn"}[i%2])})
		}
	}
	if _, err := s.LinkBranch(ctx, tk.ID, testRepo, "gone"); err != nil {
		t.Fatal(err)
	}
	m = drive(t, m, tea.WindowSizeMsg{Width: 100, Height: height})
	m = openLink(t, m)
	a := m.(app)
	a.lp.extra = []string{"/work/two", "/work/three"}
	return drive(t, a, a.loadLinkPicker(a.lp.task, a.lp.extra, true)()), s, tk
}

// checkLinkBox checks the box fits the screen with its title and prompt, and
// shows the highlighted row under its repo's heading.
func checkLinkBox(t *testing.T, m tea.Model) {
	t.Helper()
	a := m.(app)
	view := ansi.Strip(a.linkPickerView())
	lines := strings.Split(view, "\n")
	if len(lines) > a.height-2 { // the app's header and footer stay visible
		t.Fatalf("box is %d lines on a %d-row terminal:\n%s", len(lines), a.height, view)
	}
	screen := ansi.Strip(m.View().Content)
	if !strings.Contains(screen, "branches of") || !strings.Contains(screen, "❯") {
		t.Fatalf("title or prompt is off the screen:\n%s", screen)
	}
	cur, ok := a.lp.current()
	if !ok {
		t.Fatal("nothing highlighted")
	}
	heading := ""
	for _, l := range lines {
		if i := strings.Index(l, "/work/"); i >= 0 {
			heading = strings.Fields(l[i:])[0]
		}
		if strings.Contains(l, " "+cur.name+" ") && strings.Contains(l, a.styles.Glyphs.SelBar) {
			if heading != cur.repo {
				t.Fatalf("%s is under heading %q, want %q:\n%s", cur.name, heading, cur.repo, view)
			}
			return
		}
	}
	t.Fatalf("highlighted row %s is not shown:\n%s", cur.name, view)
}

func TestLinkPickerLongListOnShortTerminal(t *testing.T) {
	down, up := tea.KeyPressMsg{Code: tea.KeyDown}, tea.KeyPressMsg{Code: tea.KeyUp}
	for name, setup := range map[string][]tea.Msg{
		"all":        nil,
		"re-linking": {tea.KeyPressMsg{Code: tea.KeyEnter}}, // the first row is the missing link
		"filtered":   {keyPress('o'), keyPress('n')},
	} {
		for _, height := range []int{12, 16, 40} {
			t.Run(fmt.Sprintf("%s/%d", name, height), func(t *testing.T) {
				m, _, _ := longLinkApp(t, height)
				for _, k := range setup {
					m = drive(t, m, k)
				}
				if name == "re-linking" && !strings.Contains(m.View().Content, "re-linking gone") {
					t.Fatal("no re-link line")
				}
				n := m.(app).lp.rowCount()
				if n <= pickerMaxRows {
					t.Fatalf("only %d rows", n)
				}
				for _, k := range []tea.Msg{down, up} {
					for range n {
						checkLinkBox(t, m)
						m = drive(t, m, k)
					}
				}
				if sel := m.(app).lp.sel; sel != 0 {
					t.Errorf("sel = %d back at the top", sel)
				}
			})
		}
	}
}

func TestLinkPickerDigits(t *testing.T) {
	ctx := context.Background()
	m, s, tk := longLinkApp(t, 14)
	for range 12 {
		m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	// The digit picks the row numbered so on screen, not that row of the list.
	a := m.(app)
	top, end := a.lp.window(a.lp.matches(), a.height)
	want := a.lp.matches()[top+1]
	m = drive(t, m, keyPress('2'))
	links, _ := s.TaskBranches(ctx, tk.ID)
	if last := links[len(links)-1]; len(links) != 2 || last.Branch != want.name || last.RepoPath != want.repo {
		t.Fatalf("links = %+v, want %+v added", links, want)
	}
	// One past the visible rows is filter text.
	digit := rune('1' + end - top)
	m = drive(t, m, keyPress(digit))
	if got := m.(app).lp.query; got != string(digit) {
		t.Errorf("query = %q, want %q", got, string(digit))
	}
	if links, _ = s.TaskBranches(ctx, tk.ID); len(links) != 2 {
		t.Errorf("a digit with no row changed the links: %+v", links)
	}
}

func TestLinkPickerEscCancelsRelinkFirst(t *testing.T) {
	m, _, _ := longLinkApp(t, 20)
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if a := m.(app); !a.lp.open || a.lp.relinkID != 0 || a.lp.note != 0 {
		t.Fatalf("after esc: open=%v relinkID=%d note=%d", a.lp.open, a.lp.relinkID, a.lp.note)
	}
	if m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyEscape}); m.(app).lp.open {
		t.Error("second esc should close the picker")
	}
}

func TestLinkPickerUnlinkMissing(t *testing.T) {
	ctrlX := tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl}
	m, s, tk := longLinkApp(t, 20)
	m = drive(t, m, ctrlX)
	if links, _ := s.TaskBranches(context.Background(), tk.ID); len(links) != 0 {
		t.Errorf("links = %+v", links)
	}
	if cur, _ := m.(app).lp.current(); cur.name != "repo-a-on" {
		t.Errorf("highlight on %+v, want the next row", cur)
	}
	// Not on a missing row: nothing happens.
	m = drive(t, m, ctrlX)
	if a := m.(app); a.lp.query != "" || a.lp.rowCount() != 24 {
		t.Errorf("query=%q rows=%d", a.lp.query, a.lp.rowCount())
	}
}

func TestLinkPickerReloadKeepsQueryAndCursor(t *testing.T) {
	m, _, _ := longLinkApp(t, 14)
	m = drive(t, m, keyPress('t'))
	for range 9 {
		m = drive(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	want, _ := m.(app).lp.current()
	next, cmd := m.(app).submitLinkRepo(m.(app).lp.taskID, "/work/empty")
	m = drive(t, next, cmd())
	a := m.(app)
	if got, _ := a.lp.current(); a.lp.query != "t" || got.name != want.name {
		t.Errorf("query=%q current=%s, want t and %s", a.lp.query, got.name, want.name)
	}
	// A shorter list pulls the highlight back onto a row.
	a.openLinkPicker(linkPickerLoadedMsg{task: a.lp.task, rows: a.lp.matches()[:2], reopen: true})
	if _, ok := a.lp.current(); !ok || a.lp.top != 0 {
		t.Errorf("sel=%d top=%d after the list shrank", a.lp.sel, a.lp.top)
	}
}

func TestLinkPickerDegradesQuietly(t *testing.T) {
	for name, err := range map[string]error{
		"no git":     vcs.ErrNoGit,
		"not a repo": fmt.Errorf("x: %w", vcs.ErrNotARepo),
	} {
		t.Run(name, func(t *testing.T) {
			m, _, _ := linkApp(t, &fakeVCS{err: err})
			m = drive(t, m, keyPress('L'))
			a := m.(app)
			if a.lp.open || a.modal.Active() || a.status.text == "" {
				t.Errorf("open=%v status=%q", a.lp.open, a.status.text)
			}
		})
	}
	t.Run("no cwd", func(t *testing.T) {
		m, s := newTestApp(t)
		if _, err := s.AddTask(context.Background(), "x"); err != nil {
			t.Fatal(err)
		}
		a := m.(app)
		a.vcs, a.startCwd = &fakeVCS{}, ""
		m = drive(t, a, refreshMsg{})
		m = drive(t, m, keyPress('L'))
		if m.(app).lp.open || m.(app).status.text == "" {
			t.Errorf("open=%v status=%q", m.(app).lp.open, m.(app).status.text)
		}
	})
}

func TestHasTaskHint(t *testing.T) {
	h := []string{"task-79", "sub-79"}
	for name, want := range map[string]bool{
		"task-79/x": true, "x/sub-79": true, "task-790/x": false, "other": false,
	} {
		if got := hasTaskHint(name, h); got != want {
			t.Errorf("hasTaskHint(%q) = %v", name, got)
		}
	}
}
