package tui

// An agent's file edits as the diff view draws them. An agent sends the
// text before and after, of the whole file or of a piece of it.

import (
	"strings"

	chromastyles "github.com/alecthomas/chroma/v2/styles"

	"github.com/jwstover/tend/internal/vcs"
)

const (
	diffContext = 3
	// maxDiffCells bounds the table a diff is worked out in; past it the
	// old lines are shown as removed and the new as added.
	maxDiffCells = 4_000_000
)

// editDiff is one edit of a file. start is the line its texts begin at, 0
// when that is not known, and no line is then numbered.
func editDiff(path string, old *string, updated string, start int) vcs.File {
	f := vcs.File{OldPath: path, NewPath: path, Status: vcs.StatusModified}
	var a []string
	if old == nil {
		f.OldPath, f.Status, start = "", vcs.StatusAdded, 1
	} else {
		a = splitLines(*old)
	}
	lines := diffLines(a, splitLines(updated))
	oldNo, newNo := start, start
	for i := range lines {
		l := &lines[i]
		switch l.Kind {
		case vcs.LineAdd:
			f.Added++
		case vcs.LineDel:
			f.Removed++
		}
		if start == 0 {
			continue
		}
		if l.Kind != vcs.LineAdd {
			l.OldNo = oldNo
			oldNo++
		}
		if l.Kind != vcs.LineDel {
			l.NewNo = newNo
			newNo++
		}
	}
	f.Hunks = hunks(lines, start)
	return f
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// diffLines is the two texts as one list of kept, removed and added lines,
// by the longest common subsequence of what differs between them.
func diffLines(a, b []string) []vcs.Line {
	head := 0
	for head < len(a) && head < len(b) && a[head] == b[head] {
		head++
	}
	tail := 0
	for tail < len(a)-head && tail < len(b)-head && a[len(a)-1-tail] == b[len(b)-1-tail] {
		tail++
	}
	out := make([]vcs.Line, 0, max(len(a), len(b)))
	add := func(kind vcs.LineKind, lines []string) {
		for _, l := range lines {
			out = append(out, vcs.Line{Kind: kind, Text: l})
		}
	}
	add(vcs.LineContext, a[:head])
	x, y := a[head:len(a)-tail], b[head:len(b)-tail]
	n, m := len(x), len(y)
	if n == 0 || m == 0 || n > maxDiffCells/(m+1) {
		add(vcs.LineDel, x)
		add(vcs.LineAdd, y)
	} else {
		// common[i][j] is how much x[i:] and y[j:] share.
		common := make([]int32, (n+1)*(m+1))
		at := func(i, j int) int { return i*(m+1) + j }
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if x[i] == y[j] {
					common[at(i, j)] = common[at(i+1, j+1)] + 1
				} else {
					common[at(i, j)] = max(common[at(i+1, j)], common[at(i, j+1)])
				}
			}
		}
		i, j := 0, 0
		for i < n || j < m {
			switch {
			case i < n && j < m && x[i] == y[j]:
				add(vcs.LineContext, x[i:i+1])
				i, j = i+1, j+1
			case i < n && (j == m || common[at(i+1, j)] >= common[at(i, j+1)]):
				add(vcs.LineDel, x[i:i+1])
				i++
			default:
				add(vcs.LineAdd, y[j:j+1])
				j++
			}
		}
	}
	add(vcs.LineContext, a[len(a)-tail:])
	return out
}

// hunks cuts the lines down to what changed and a little around it.
func hunks(lines []vcs.Line, start int) []vcs.Hunk {
	keep := make([]bool, len(lines))
	for i, l := range lines {
		if l.Kind == vcs.LineContext {
			continue
		}
		for j := max(i-diffContext, 0); j <= min(i+diffContext, len(lines)-1); j++ {
			keep[j] = true
		}
	}
	var out []vcs.Hunk
	oldNo, newNo := max(start, 1), max(start, 1)
	open := false
	for i, l := range lines {
		if keep[i] {
			if !open {
				out = append(out, vcs.Hunk{OldStart: oldNo, NewStart: newNo})
				open = true
			}
			h := &out[len(out)-1]
			h.Lines = append(h.Lines, l)
			if l.Kind != vcs.LineAdd {
				h.OldLines++
			}
			if l.Kind != vcs.LineDel {
				h.NewLines++
			}
		} else {
			open = false
		}
		if l.Kind != vcs.LineAdd {
			oldNo++
		}
		if l.Kind != vcs.LineDel {
			newNo++
		}
	}
	return out
}

// editLines draws up to limit rows of the edits, and says how many more
// there are. Where the lines are not numbered the hunk headers, which
// would number them, are left out.
func editLines(st Styles, files []vcs.File, width, limit int) []string {
	if len(files) == 0 {
		return nil
	}
	rows := BuildRows(vcs.Diff{Files: files}, vcs.Diff{}, nil)
	numbered := false
	for _, r := range rows {
		numbered = numbered || r.OldNo > 0 || r.NewNo > 0
	}
	if !numbered {
		kept := rows[:0]
		for _, r := range rows {
			if r.Kind != RowHunkHeader {
				kept = append(kept, r)
			}
		}
		rows = kept
	}
	gw := gutterWidth(rows)
	opts := DiffRenderOpts{Styles: st, Highlight: true}
	style := chromastyles.Get(st.DiffChroma)
	n := min(len(rows), limit)
	out := make([]string, 0, n+1)
	for _, r := range rows[:n] {
		r.Text = sanitize(r.Text)
		out = append(out, renderRow(r, false, gw, width, opts, style))
	}
	if more := len(rows) - n; more > 0 {
		out = append(out, st.Muted.Render(moreLines(st, more, "")))
	}
	return out
}
