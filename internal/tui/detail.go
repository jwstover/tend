package tui

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	glamouransi "charm.land/glamour/v2/ansi"
	glamourstyles "charm.land/glamour/v2/styles"
	"github.com/charmbracelet/x/ansi"

	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/workflow"
)

// newBodyRenderer builds a glamour renderer wrapped to the detail pane
// width, in colors for a dark or light terminal background. Glamour rendering
// is pure, so calling it inside Update is safe.
func newBodyRenderer(width int, isDark bool) (*glamour.TermRenderer, error) {
	if width < 10 {
		width = 10
	}
	return glamour.NewTermRenderer(
		glamour.WithStyles(bodyStyle(isDark)),
		glamour.WithWordWrap(width),
	)
}

// bodyStyle is glamour's stock style for the background, with two changes
// on light:
//   - Inline code is a darker red: the stock coral on light gray is too
//     faint to read.
//   - Code blocks use a named chroma theme. Glamour registers a style's own
//     Chroma colors once per process, so whichever background rendered a
//     code block first would color every later one.
func bodyStyle(isDark bool) glamouransi.StyleConfig {
	if isDark {
		return glamourstyles.DarkStyleConfig
	}
	st := glamourstyles.LightStyleConfig
	code := "#B91C1C"
	st.Code.Color = &code
	st.CodeBlock.Chroma = nil
	st.CodeBlock.Theme = "github"
	return st
}

// renderDetail builds the full detail pane content: a compact metadata
// header, the glamour-rendered body, the sub-task checklist with progress,
// the URLs detected in the body, the task's dependencies in both
// directions, and the task's note log. It is agnostic to where t sits in
// the tree: a sub-task renders exactly like a top-level task. blockers
// are the tasks t waits on, blocking the ones waiting on t. width wraps
// the log entries to the pane.
func renderDetail(t task.Task, children, blockers, blocking []task.Task, log []task.LogEntry,
	sessions []task.Session, runs []runSummary, tags []string, renderer *glamour.TermRenderer,
	styles Styles, width int) string {
	g := styles.Glyphs
	var b strings.Builder

	// Line 1: id + state (glyph, color, label — three signals).
	b.WriteString(" " + styles.DetailID.Render(fmt.Sprintf("#%d", t.ID)) + "  ")
	b.WriteString(styles.State[t.State].Bold(true).Render(g.State[t.State] + " " + string(t.State)))
	b.WriteString("\n")

	// Line 2: tags · due · priority — only what's set. Unlike the list
	// row's fixed-width cell, every tag is shown here.
	var meta []string
	if len(tags) > 0 {
		shown := make([]string, len(tags))
		for i, tag := range tags {
			shown[i] = "#" + tag
		}
		meta = append(meta, styles.DetailLabel.Render("tags ")+
			styles.Dimmed.Render(strings.Join(shown, " ")))
	}
	if t.Due != nil {
		label, style := dueLabel(*t.Due, styles, time.Now())
		meta = append(meta, styles.DetailLabel.Render("due ")+style.Render(label))
	}
	if letter := task.PriorityLetter(t.Priority); letter != "" {
		meta = append(meta, styles.DetailLabel.Render("pri ")+styles.Priority[*t.Priority].Render(g.Flag+letter))
	}
	if len(meta) > 0 {
		b.WriteString("  " + strings.Join(meta, "   ") + "\n")
	}

	// Line 3: created / updated, faint.
	now := time.Now().UTC()
	b.WriteString("  " + styles.DetailFaint.Render(
		"created "+t.CreatedAt.Format("Jan 2")+" · updated "+relTime(t.UpdatedAt, now)) + "\n")

	if strings.TrimSpace(t.BodyMD) == "" {
		b.WriteString("\n  " + styles.Muted.Render("no body — ") +
			styles.FooterKey.Render("e") + styles.Muted.Render(" opens $EDITOR") + "\n")
	} else if renderer != nil {
		if out, err := renderer.Render(t.BodyMD); err == nil {
			b.WriteString(out)
		} else {
			b.WriteString("\n" + t.BodyMD + "\n")
		}
	} else {
		b.WriteString("\n" + t.BodyMD + "\n")
	}

	if urls := taskURLs(t, log); len(urls) > 0 {
		noun := "links"
		if len(urls) == 1 {
			noun = "link"
		}
		b.WriteString("\n" + "  " + styles.Link.Render(g.Link+" ") +
			styles.Muted.Render(fmt.Sprintf("%d %s detected — ", len(urls), noun)) +
			styles.FooterKey.Render("o") + styles.Muted.Render(" to open") + "\n")
		for i, u := range urls {
			b.WriteString("  " + styles.Muted.Render(fmt.Sprintf("[%d] ", i+1)) + styles.Link.Render(u.label()) + "\n")
		}
	}

	if len(children) > 0 {
		done := 0
		for _, c := range children {
			if c.State == task.StateDone {
				done++
			}
		}
		count := styles.SubPartial
		if done == len(children) {
			count = styles.SubFull
		}
		b.WriteString("\n" + "  " + styles.SubHeader.Render("SUB-TASKS") + "  " +
			count.Render(fmt.Sprintf("%d/%d", done, len(children))) + "\n")
		for _, c := range children {
			if c.State.Closed() {
				b.WriteString("  " + styles.CheckDone.Render(g.BoxChecked) + " " +
					styles.SubDoneText.Render(c.Title) + "\n")
			} else {
				b.WriteString("  " + styles.CheckOpen.Render(g.BoxUnchecked) + " " +
					styles.Title.Render(c.Title) + "\n")
			}
		}
	}

	// BLOCKED BY reads like SUB-TASKS, but the count is what is still in
	// the way: `N open` in the blocked colour, or `all done` in green once
	// nothing holds the task up any more. A done blocker is checked off;
	// an open one wears its own state glyph, since "waiting on a task in
	// review" and "waiting on one still in the inbox" are different waits.
	if len(blockers) > 0 {
		open := len(task.OpenBlockers(blockers))
		count := styles.SubFull.Render("all done")
		if open > 0 {
			count = styles.State[task.StateBlocked].Render(fmt.Sprintf("%d open", open))
		}
		b.WriteString("\n" + "  " + styles.SubHeader.Render("BLOCKED BY") + "  " + count + "\n")
		for _, blk := range blockers {
			b.WriteString("  " + dependencyRowLine(styles, blk) + "\n")
		}
		b.WriteString("  " + styles.Muted.Render("press ") + styles.FooterKey.Render("b") +
			styles.Muted.Render(" to edit dependencies") + "\n")
	}

	// BLOCKS is the reverse edge: what comes free when this task is done.
	if len(blocking) > 0 {
		b.WriteString("\n" + "  " + styles.SubHeader.Render("BLOCKS") + "  " +
			styles.Muted.Render(fmt.Sprintf("%d", len(blocking))) + "\n")
		for _, dep := range blocking {
			b.WriteString("  " + dependencyRowLine(styles, dep) + "\n")
		}
	}

	if len(sessions) > 0 {
		b.WriteString("\n" + "  " + styles.SubHeader.Render("SESSIONS") + "  " +
			styles.Muted.Render(fmt.Sprintf("%d", len(sessions))) + "\n")
		for i, sess := range sessions {
			mark, markStyle := sessionStatusCell(styles, sess.Status)
			b.WriteString("  " + styles.Muted.Render(fmt.Sprintf("[%d] ", i+1)) +
				markStyle.Render(mark) + " " +
				styles.Link.Render(sess.Label) + "  " +
				styles.DetailFaint.Render(sessionKind(sess)+" · "+relTime(sess.LastActiveAt, now)) + "\n")
		}
		b.WriteString("  " + styles.Muted.Render("press ") + styles.FooterKey.Render("r") +
			styles.Muted.Render(" to resume or launch another") + "\n")
	}

	// WORKFLOWS mirrors SESSIONS: one row per run, newest first, with the
	// run's state as a glyph from the same family (runStateCell), the
	// workflow and current step, and how it is doing. Watching one is `v`.
	// A run waiting at a gate wears the blocked glyph and state (its
	// SessionStatus), and the hint says the run view is where to decide it.
	if len(runs) > 0 {
		b.WriteString("\n" + "  " + styles.SubHeader.Render("WORKFLOWS") + "  " +
			styles.Muted.Render(fmt.Sprintf("%d", len(runs))) + "\n")
		waiting := false
		for i, r := range runs {
			mark, markStyle := runStateCell(styles, r.shown())
			name, meta := runSummaryLine(styles, r, now, styles.DetailFaint)
			b.WriteString("  " + styles.Muted.Render(fmt.Sprintf("[%d] ", i+1)) +
				markStyle.Render(mark) + " " + styles.Link.Render(name) + "  " + meta + "\n")
			waiting = waiting || r.run.State == workflow.RunWaitingReview
		}
		hint := " to watch a run"
		if waiting {
			hint = " to review the waiting gate"
		}
		b.WriteString("  " + styles.Muted.Render("press ") + styles.FooterKey.Render("v") +
			styles.Muted.Render(hint) + "\n")
	}

	if len(log) > 0 {
		b.WriteString("\n" + "  " + styles.SubHeader.Render("LOG") + "  " +
			styles.Muted.Render(fmt.Sprintf("%d", len(log))) + "\n")
		// "Jan _2 15:04" is fixed-width, so entries align and wrapped
		// continuation lines hang under the text, not the timestamp.
		const tsWidth = 12
		for _, n := range log {
			ts := n.CreatedAt.Local().Format("Jan _2 15:04")
			wrapped := strings.Split(ansi.Wrap(n.Body, max(width-tsWidth-6, 20), ""), "\n")
			b.WriteString("  " + styles.DetailFaint.Render(ts) + "  " + wrapped[0] + "\n")
			for _, l := range wrapped[1:] {
				b.WriteString(strings.Repeat(" ", tsWidth+4) + l + "\n")
			}
		}
	}

	return b.String()
}

// dependencyRowLine renders one task in a BLOCKED BY or BLOCKS row: a
// done task is checked off and struck through like a done sub-task, any
// other shows its state glyph in its state colour, and the id trails
// dimmed so a task can be found from here.
func dependencyRowLine(styles Styles, t task.Task) string {
	g := styles.Glyphs
	id := styles.DetailFaint.Render(fmt.Sprintf("#%d", t.ID))
	if t.State.Closed() {
		return styles.CheckDone.Render(g.BoxChecked) + " " +
			styles.SubDoneText.Render(t.Title) + "  " + id
	}
	return styles.State[t.State].Render(g.State[t.State]) + " " +
		styles.Title.Render(t.Title) + "  " + id
}

// relTime renders an update timestamp as a short relative age, falling
// back to a date past a week.
func relTime(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.Format("Jan 2")
	}
}

// link is one openable URL plus the display title from a markdown-style
// [title](url) occurrence; title is empty for bare URLs.
type link struct {
	title string
	url   string
}

// label is what link lists show: the markdown title when one was given,
// the URL otherwise.
func (l link) label() string {
	if l.title != "" {
		return l.title
	}
	return l.url
}

// linkRe matches a markdown link (capturing title and URL) or, failing
// that, a bare URL.
var linkRe = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^\s()]+)\)|https?://[^\s<>()\[\]"']+`)

// taskURLs collects the unique links across a task's body and its log
// entries: body links first, then log links in entry order.
func taskURLs(t task.Task, log []task.LogEntry) []link {
	parts := make([]string, 0, len(log)+1)
	parts = append(parts, t.BodyMD)
	for _, n := range log {
		parts = append(parts, n.Body)
	}
	return extractLinks(strings.Join(parts, "\n"))
}

// extractLinks finds the unique links in a markdown body, in order of
// first appearance. A markdown [title](url) keeps its title; a bare URL
// has none. Duplicate URLs collapse to one entry, and a titled occurrence
// backfills the title of an earlier bare one. TODO(owner):
// link-under-cursor selection instead of first/all.
func extractLinks(md string) []link {
	at := map[string]int{}
	var links []link
	for _, m := range linkRe.FindAllStringSubmatch(md, -1) {
		l := link{title: m[1], url: m[2]}
		if l.url == "" {
			l.url = strings.TrimRight(m[0], ".,;:")
		}
		if i, ok := at[l.url]; ok {
			if links[i].title == "" {
				links[i].title = l.title
			}
			continue
		}
		at[l.url] = len(links)
		links = append(links, l)
	}
	return links
}

// openURLCmd opens a URL with the OS opener off the update loop.
func openURLCmd(url string) tea.Cmd {
	return func() tea.Msg {
		opener := "xdg-open"
		if runtime.GOOS == "darwin" {
			opener = "open"
		}
		if err := exec.Command(opener, url).Run(); err != nil {
			return errMsg{fmt.Errorf("opening %s: %w", url, err)}
		}
		return statusMsg{kind: flashLink, text: "opened " + url}
	}
}

// editBodyCmd writes the body to a temp file and suspends the TUI to run
// $EDITOR on it; the callback message carries the file for reading back.
func editBodyCmd(t task.Task) tea.Cmd {
	id := t.ID
	return editInEditorCmd(fmt.Sprintf("tend-%d-*.md", t.ID), t.BodyMD, func(path string, err error) tea.Msg {
		return editorFinishedMsg{id: id, path: path, err: err}
	})
}

// editInEditorCmd is the $EDITOR round-trip shared by the task body and a
// workflow step's prompt: content goes to a temp file named after pattern,
// the terminal is handed to the editor on it, and done receives the path
// (still on disk -- the caller reads and removes it) once the editor exits.
func editInEditorCmd(pattern, content string, done func(path string, err error) tea.Msg) tea.Cmd {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return errCmd(fmt.Errorf("creating temp file: %w", err))
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		os.Remove(f.Name())
		return errCmd(fmt.Errorf("writing temp file: %w", err))
	}
	f.Close()

	parts := strings.Fields(editorCommand())
	c := exec.Command(parts[0], append(parts[1:], f.Name())...)
	path := f.Name()
	return tea.ExecProcess(c, func(err error) tea.Msg {
		return done(path, err)
	})
}

func editorCommand() string {
	if v := os.Getenv("VISUAL"); v != "" {
		return v
	}
	if v := os.Getenv("EDITOR"); v != "" {
		return v
	}
	return "vi"
}

func errCmd(err error) tea.Cmd {
	return func() tea.Msg { return errMsg{err} }
}
