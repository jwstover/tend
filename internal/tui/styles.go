package tui

import (
	"image/color"
	"os"

	"charm.land/lipgloss/v2"

	"github.com/jwstover/tend/internal/task"
)

// token is one semantic color from the design spec, carrying both
// background variants. Components never see a hex directly — they go
// through the resolved palette.
type token struct{ dark, light string }

// Semantic tokens (design spec §01). Each pairs the dark and light hex.
var (
	tokFg     = token{"#C9D1D9", "#1B2026"}
	tokFgDim  = token{"#8B949E", "#5A6573"}
	tokMuted  = token{"#6E7681", "#767676"}
	tokFaint  = token{"#4A525C", "#878D94"} // light value interpolated; spec omits it
	tokBorder = token{"#30363D", "#C5CAD1"}
	tokRule   = token{"#21262D", "#DADADA"}

	tokAccent   = token{"#4A90D9", "#2066AC"}
	tokAccentBg = token{"#1A2744", "#E9F0F7"}
	tokLink     = token{"#1AB8E8", "#007A9E"}

	tokInbox    = token{"#E8833A", "#C2410C"}
	tokTodo     = token{"#8B98A8", "#5A6573"}
	tokDoing    = token{"#F2C94C", "#A16207"}
	tokReview   = token{"#58A6FF", "#2066AC"} // blue: handed off, waiting on eyes
	tokBlocked  = token{"#F85149", "#DC2626"}
	tokDone     = token{"#6E7681", "#909090"} // gray: done recedes, it doesn't celebrate
	tokSomeday  = token{"#A371F7", "#4E46D7"}
	tokCanceled = token{"#565E68", "#A8A8A8"} // muted gray, dimmer than done: closed without being done

	tokComplete  = token{"#3FB950", "#16A34A"} // completion signals ONLY (▣, full N/M)
	tokOverdue   = token{"#F85149", "#DC2626"}
	tokDueToday  = token{"#E3B341", "#C66A00"}
	tokDueFuture = token{"#8B949E", "#767676"}
	tokP1        = token{"#F85149", "#DC2626"}
	tokP2        = token{"#E3B341", "#C66A00"}
	tokP3        = token{"#58A6FF", "#2066AC"}
	tokP4        = token{"#6E7681", "#767676"} // D: quiet; spec only names 1–3

	// Diff viewer (diffrender.go): row backgrounds for added/removed lines
	// and the cursor row's tint over a context line.
	tokDiffAddBg = token{"#12261E", "#DAFBE1"}
	tokDiffDelBg = token{"#2D1517", "#FFEBE9"}
	tokDiffCurBg = token{"#1F2A3A", "#DCE8F5"}
)

// palette is the token table resolved for the active terminal background.
type palette struct {
	Fg, FgDim, Muted, Faint color.Color
	Border, Rule            color.Color
	Accent, AccentBg, Link  color.Color

	Inbox, Todo, Doing, Review, Blocked, Done, Canceled, Someday color.Color

	Complete, Overdue, DueToday, DueFuture color.Color
	P1, P2, P3, P4                         color.Color

	DiffAddBg, DiffDelBg, DiffCurBg color.Color
}

func newPalette(isDark bool) palette {
	pick := func(t token) color.Color {
		return lipgloss.LightDark(isDark)(lipgloss.Color(t.light), lipgloss.Color(t.dark))
	}
	return palette{
		Fg: pick(tokFg), FgDim: pick(tokFgDim), Muted: pick(tokMuted), Faint: pick(tokFaint),
		Border: pick(tokBorder), Rule: pick(tokRule),
		Accent: pick(tokAccent), AccentBg: pick(tokAccentBg), Link: pick(tokLink),
		Inbox: pick(tokInbox), Todo: pick(tokTodo), Doing: pick(tokDoing), Review: pick(tokReview),
		Blocked: pick(tokBlocked), Done: pick(tokDone), Canceled: pick(tokCanceled), Someday: pick(tokSomeday),
		Complete: pick(tokComplete), Overdue: pick(tokOverdue),
		DueToday: pick(tokDueToday), DueFuture: pick(tokDueFuture),
		P1: pick(tokP1), P2: pick(tokP2), P3: pick(tokP3), P4: pick(tokP4),
		DiffAddBg: pick(tokDiffAddBg), DiffDelBg: pick(tokDiffDelBg), DiffCurBg: pick(tokDiffCurBg),
	}
}

// glyphs is the symbol set, chosen once at startup. Widths are identical
// in both sets so nothing in the layout depends on which one renders.
type glyphs struct {
	State map[task.State]string
	// Session is the agent-session status marker. Width 1 like every other
	// glyph here: an earlier design used ⚡/⏸, but both are East Asian Wide
	// and would push every following column one cell right on the rows
	// that carry them.
	//
	// Deliberately a different family from State — circled operators, not
	// plain circles — because the two sit in adjacent columns on a list
	// row and mean different things. Sharing ⊘/✓ across both would render
	// a blocked task with a blocked session as two identical glyphs side
	// by side in the same color.
	Session map[task.SessionStatus]string

	SelBar                   string // selection gutter bar
	CaretClosed, CaretOpen   string // disclosure carets
	BoxChecked, BoxUnchecked string // sub-task checkboxes
	Flag                     string // priority flag
	Archived                 string // archived-project marker in the projects column
	Link                     string // detected-URL marker
	Plus                     string // capture flash / quick-add marker
	Pen                      string // edit-saved flash marker
	RuleH, RuleV             string // section rules / pane divider
	TeeDown, TeeUp           string // rule-to-divider joins (┬ ┴)
	TeeRight, TeeLeft        string // box-internal divider joins (├ ┤)
	Ellipsis                 string // title truncation

	ProgressOn, ProgressOff    string // triage progress segments (▰ ▱)
	BoxTL, BoxTR, BoxBL, BoxBR string // triage card corners (┌ ┐ └ ┘)
	ZeroMark                   string // inbox-zero celebration mark

	// The header's usage gauges (quota.go). A gauge's end cells are drawn
	// apart from its middle ones so a font with joined caps can draw one
	// continuous rounded bar; the plain sets repeat one glyph throughout.
	GaugeLeftOn, GaugeMidOn, GaugeRightOn    string
	GaugeLeftOff, GaugeMidOff, GaugeRightOff string
}

func unicodeGlyphs() glyphs {
	return glyphs{
		State: map[task.State]string{
			task.StateInbox:    "●",
			task.StateTodo:     "○",
			task.StateDoing:    "◐",
			task.StateReview:   "◎",
			task.StateBlocked:  "⊘",
			task.StateDone:     "✓",
			task.StateCanceled: "⊖",
			task.StateSomeday:  "◇",
		},
		Session: map[task.SessionStatus]string{
			task.SessionStarting: "◌",
			task.SessionWorking:  "◉",
			task.SessionBlocked:  "⊗",
			task.SessionIdle:     "⊙",
			task.SessionEnded:    "·",
			task.SessionUnknown:  " ",
		},
		SelBar:      "▌",
		CaretClosed: "▸", CaretOpen: "▾",
		BoxChecked: "▣", BoxUnchecked: "▢",
		Flag: "⚑", Archived: "▫", Link: "↗",
		Plus: "✚", Pen: "✎",
		RuleH: "─", RuleV: "│", TeeDown: "┬", TeeUp: "┴",
		TeeRight: "├", TeeLeft: "┤",
		Ellipsis: "…",

		ProgressOn: "▰", ProgressOff: "▱",
		BoxTL: "┌", BoxTR: "┐", BoxBL: "└", BoxBR: "┘",
		ZeroMark: "◖ ◗",

		GaugeLeftOn: "▰", GaugeMidOn: "▰", GaugeRightOn: "▰",
		GaugeLeftOff: "▱", GaugeMidOff: "▱", GaugeRightOff: "▱",
	}
}

// nerdGlyphs is the unicode set with Nerd Font glyphs where a Nerd Font
// draws something better. Every override is a single BMP private-use
// codepoint, which measures one cell; the nf-md-* icons in plane 15 are
// avoided because terminals disagree on their width.
func nerdGlyphs() glyphs {
	g := unicodeGlyphs()
	// Fira Code's progress bar (extra-progress_{empty,full}_{left,mid,right}).
	g.GaugeLeftOff, g.GaugeMidOff, g.GaugeRightOff = "", "", ""
	g.GaugeLeftOn, g.GaugeMidOn, g.GaugeRightOn = "", "", ""
	return g
}

// glyphsFor picks the symbol set TEND_GLYPHS names: "nerd" for a terminal
// with a Nerd Font, "ascii" for one without usable Unicode, anything else
// the unicode set. Neither a Nerd Font nor broken Unicode can be detected
// from inside the terminal, so this is the user's to say.
func glyphsFor(name string) glyphs {
	switch name {
	case "nerd":
		return nerdGlyphs()
	case "ascii":
		return asciiGlyphs()
	default:
		return unicodeGlyphs()
	}
}

// asciiGlyphs is the documented fallback set for terminals without
// usable Unicode, selected with TEND_GLYPHS=ascii.
func asciiGlyphs() glyphs {
	return glyphs{
		State: map[task.State]string{
			task.StateInbox:    "*",
			task.StateTodo:     "o",
			task.StateDoing:    ">",
			task.StateReview:   "?",
			task.StateBlocked:  "!",
			task.StateDone:     "x",
			task.StateCanceled: "-",
			task.StateSomeday:  "~",
		},
		Session: map[task.SessionStatus]string{
			task.SessionStarting: ".",
			task.SessionWorking:  "*",
			task.SessionBlocked:  "!",
			task.SessionIdle:     "o",
			task.SessionEnded:    "-",
			task.SessionUnknown:  " ",
		},
		SelBar:      ">",
		CaretClosed: ">", CaretOpen: "v",
		BoxChecked: "[x]", BoxUnchecked: "[ ]",
		Flag: "!", Archived: "-", Link: "->",
		Plus: "+", Pen: "~",
		RuleH: "-", RuleV: "|", TeeDown: "+", TeeUp: "+",
		TeeRight: "+", TeeLeft: "+",
		Ellipsis: ".",

		ProgressOn: "#", ProgressOff: "·",
		BoxTL: "+", BoxTR: "+", BoxBL: "+", BoxBR: "+",
		ZeroMark: `\o/`,

		GaugeLeftOn: "#", GaugeMidOn: "#", GaugeRightOn: "#",
		GaugeLeftOff: "-", GaugeMidOff: "-", GaugeRightOff: "-",
	}
}

// Styles collects every lipgloss style the TUI uses, derived from the
// semantic palette — never an inline hex outside this file.
type Styles struct {
	Palette palette
	Glyphs  glyphs

	// Chrome.
	HeaderApp  lipgloss.Style // "tend" — accent bold
	HeaderSep  lipgloss.Style // "·" separators — faint
	HeaderView lipgloss.Style // view label — bold fg
	InboxNudge lipgloss.Style // "● N in inbox" — inbox orange
	CountNum   lipgloss.Style // shown count — bold fg
	CountLabel lipgloss.Style // "shown" — muted
	Rule       lipgloss.Style // ─ rules and the │ pane divider
	FooterKey  lipgloss.Style // key hints — accent bold
	FooterDesc lipgloss.Style // hint labels — muted

	// Header usage gauges (quota.go), by how much of the limit is spent.
	QuotaOK   lipgloss.Style // under 60% — dim fg
	QuotaWarn lipgloss.Style // 60% and up — amber
	QuotaHot  lipgloss.Style // over 80% — red

	// List rows.
	SelBar     lipgloss.Style // ▌ gutter bar
	Title      lipgloss.Style
	TitleDone  lipgloss.Style // gray + strikethrough
	Caret      lipgloss.Style
	Tag        lipgloss.Style // #tag meta column
	DueOver    lipgloss.Style
	DueToday   lipgloss.Style
	DueFuture  lipgloss.Style
	SubFull    lipgloss.Style // N/M when complete — the only green
	SubPartial lipgloss.Style
	GroupRule  lipgloss.Style // ─ fill in group headers
	GroupCount lipgloss.Style

	// Triage view.
	ProgressDone lipgloss.Style // ▰ filled segments — complete green
	ProgressRest lipgloss.Style // ▱ unfilled segments — faint
	CardBorder   lipgloss.Style // the capture card's box — border token
	InboxZero    lipgloss.Style // "inbox zero" — complete green bold

	// Standup view.
	DayHeading lipgloss.Style // "Today · Tue Jul 7" day sections — green bold (owner's pick)

	// Shared text levels + per-state/priority color maps.
	Normal   lipgloss.Style
	Dimmed   lipgloss.Style // fgDim
	Muted    lipgloss.Style
	Faint    lipgloss.Style
	Accent   lipgloss.Style
	State    map[task.State]lipgloss.Style
	Session  map[task.SessionStatus]lipgloss.Style
	Priority map[int64]lipgloss.Style

	// Diff viewer rows (diffrender.go). The fold carets are Glyphs.CaretClosed
	// and CaretOpen, which already have unicode, nerd and ascii sets.
	DiffAdd, DiffDel, DiffCursor lipgloss.Style // row backgrounds; cursor tints context rows
	DiffHunk, DiffGutter         lipgloss.Style
	DiffFileHeader, DiffSection  lipgloss.Style
	DiffChroma                   string // chroma style name for syntax colors

	// Detail pane.
	DetailID    lipgloss.Style // "#7" — muted
	DetailLabel lipgloss.Style // "tags" / "due" / "pri" — muted
	DetailFaint lipgloss.Style // created/updated line
	SubHeader   lipgloss.Style // "SUB-TASKS" — accent bold
	CheckDone   lipgloss.Style // ▣ — complete green
	CheckOpen   lipgloss.Style // ▢ — muted
	SubDoneText lipgloss.Style // done sub-task title — dim + strikethrough
	SubSelText  lipgloss.Style // checklist row of the selected node — accent bold
	Link        lipgloss.Style

	// Inputs, panels, modals (pre-existing chrome).
	Error       lipgloss.Style
	PromptLabel lipgloss.Style
	PanelBorder lipgloss.Style
	PanelTitle  lipgloss.Style
	PanelKey    lipgloss.Style
	PanelDesc   lipgloss.Style
	ModalBorder lipgloss.Style
	ModalTitle  lipgloss.Style
}

// DefaultStyles resolves the palette for a dark background: what the TUI
// draws with until the terminal says otherwise (see app.setDark), and what
// it keeps on a terminal that never answers.
func DefaultStyles() Styles {
	return newStyles(true)
}

func newStyles(isDark bool) Styles {
	p := newPalette(isDark)
	fg := func(c color.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }

	return Styles{
		Palette: p,
		Glyphs:  glyphsFor(os.Getenv("TEND_GLYPHS")),

		HeaderApp:  fg(p.Accent).Bold(true),
		HeaderSep:  fg(p.Faint),
		HeaderView: fg(p.Fg).Bold(true),
		InboxNudge: fg(p.Inbox),
		CountNum:   fg(p.Fg).Bold(true),
		CountLabel: fg(p.Muted),
		Rule:       fg(p.Border),
		FooterKey:  fg(p.Accent).Bold(true),
		FooterDesc: fg(p.Muted),

		QuotaOK:   fg(p.FgDim),
		QuotaWarn: fg(p.DueToday).Bold(true),
		QuotaHot:  fg(p.Overdue).Bold(true),

		SelBar:     fg(p.Accent).Bold(true),
		Title:      fg(p.Fg),
		TitleDone:  fg(p.Done).Strikethrough(true),
		Caret:      fg(p.Muted),
		Tag:        fg(p.FgDim),
		DueOver:    fg(p.Overdue).Bold(true),
		DueToday:   fg(p.DueToday).Bold(true),
		DueFuture:  fg(p.DueFuture),
		SubFull:    fg(p.Complete),
		SubPartial: fg(p.Muted),
		GroupRule:  fg(p.Rule),
		GroupCount: fg(p.Muted),

		ProgressDone: fg(p.Complete),
		ProgressRest: fg(p.Faint),
		CardBorder:   fg(p.Border),
		InboxZero:    fg(p.Complete).Bold(true),

		DayHeading: fg(p.Complete).Bold(true),

		Normal: lipgloss.NewStyle(),
		Dimmed: fg(p.FgDim),
		Muted:  fg(p.Muted),
		Faint:  fg(p.Faint),
		Accent: fg(p.Accent),
		State: map[task.State]lipgloss.Style{
			task.StateInbox:    fg(p.Inbox),
			task.StateTodo:     fg(p.Todo),
			task.StateDoing:    fg(p.Doing),
			task.StateReview:   fg(p.Review),
			task.StateBlocked:  fg(p.Blocked),
			task.StateDone:     fg(p.Done),
			task.StateCanceled: fg(p.Canceled),
			task.StateSomeday:  fg(p.Someday),
		},
		Session: map[task.SessionStatus]lipgloss.Style{
			// Reuses the workflow-state colors rather than inventing a
			// second vocabulary: a session waiting on the user reads in
			// the same color a blocked task does.
			task.SessionStarting: fg(p.Todo),
			task.SessionWorking:  fg(p.Doing).Bold(true),
			task.SessionBlocked:  fg(p.Blocked).Bold(true),
			task.SessionIdle:     fg(p.Done),
			task.SessionEnded:    fg(p.Faint),
			task.SessionUnknown:  fg(p.Faint),
		},
		Priority: map[int64]lipgloss.Style{
			1: fg(p.P1).Bold(true),
			2: fg(p.P2),
			3: fg(p.P3),
			4: fg(p.P4),
		},

		DiffAdd:        lipgloss.NewStyle().Background(p.DiffAddBg),
		DiffDel:        lipgloss.NewStyle().Background(p.DiffDelBg),
		DiffCursor:     lipgloss.NewStyle().Background(p.DiffCurBg),
		DiffHunk:       fg(p.Muted),
		DiffGutter:     fg(p.Faint),
		DiffFileHeader: fg(p.Fg).Bold(true),
		DiffSection:    fg(p.Accent).Bold(true),
		DiffChroma:     map[bool]string{true: "github-dark", false: "github"}[isDark],

		DetailID:    fg(p.Muted),
		DetailLabel: fg(p.Muted),
		DetailFaint: fg(p.Faint),
		SubHeader:   fg(p.Accent).Bold(true),
		CheckDone:   fg(p.Complete),
		CheckOpen:   fg(p.Muted),
		SubDoneText: fg(p.Muted).Strikethrough(true),
		SubSelText:  fg(p.Accent).Bold(true),
		Link:        fg(p.Link),

		Error:       fg(p.Blocked).Padding(0, 1),
		PromptLabel: fg(p.Accent).Bold(true).Padding(0, 1),
		PanelBorder: lipgloss.NewStyle().
			Border(lipgloss.NormalBorder(), true, false, false, false).
			BorderForeground(p.Border).
			Padding(0, 1),
		PanelTitle: fg(p.Accent).Bold(true),
		PanelKey:   fg(p.Accent).Bold(true),
		PanelDesc:  fg(p.FgDim),
		ModalBorder: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(p.Accent).
			Padding(0, 1),
		ModalTitle: fg(p.Accent).Bold(true),
	}
}
