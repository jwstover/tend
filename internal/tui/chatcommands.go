package tui

// What an agent says it offers, read from the transcript: its slash
// commands, completed as they are typed, and the models and modes a session
// can be changed to. Both are whatever the agent sent; none are tend's to
// name. The latest of each stands, also from before the session was last
// closed for being idle.

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/task"
)

// chatMenuRows is how many commands are listed at once.
const chatMenuRows = 6

// The config options every agent has.
const (
	optionModel = "model"
	optionMode  = "mode"
)

type agentCommand struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// typed is the command as it is typed. A name that brings its own mark
// keeps it.
func (c agentCommand) typed() string {
	if strings.HasPrefix(c.Name, "$") || strings.HasPrefix(c.Name, "/") {
		return c.Name
	}
	return "/" + c.Name
}

type configOption struct {
	ID      string        `json:"id"`
	Options []configValue `json:"options"`
}

type configValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// offered is the newest list of commands and of each option's values.
func (c *chatCache) offered(items []api.TranscriptItem) (commands []agentCommand, options map[string][]configValue) {
	options = map[string][]configValue{}
	for _, it := range items {
		if it.Kind != api.TranscriptOther {
			continue
		}
		m := c.message(it)
		if m.commands != nil {
			commands = m.commands
		}
		for _, o := range m.options {
			options[o.ID] = o.Options
		}
	}
	return commands, options
}

// valueName is what a mode or model is called, or its id.
func (a app) valueName(option, value string) string {
	for _, v := range a.chat.options[option] {
		if v.Value == value && v.Name != "" {
			return oneLine(v.Name)
		}
	}
	return oneLine(value)
}

// --- completion -------------------------------------------------------------

// completions are the commands the draft could be the start of.
func (a app) completions() []agentCommand {
	c := a.chat
	draft := c.input.Value()
	if !c.composing || draft == "" || draft == c.dismissed || strings.ContainsAny(draft, " \n\t") {
		return nil
	}
	mark := draft[:1]
	if mark != "/" && mark != "$" {
		return nil
	}
	all := append(slices.Clone(c.commands), agentCommand{Name: chatExit, Description: "end the session and leave (tend)"})
	var starts, holds []agentCommand
	seen := map[string]bool{}
	want := strings.ToLower(draft[1:])
	// tend's own wins over an agent's of the same name.
	for _, cmd := range slices.Backward(all) {
		name := cmd.typed()
		if seen[name] || name[:1] != mark {
			continue
		}
		seen[name] = true
		switch lower := strings.ToLower(name[1:]); {
		case strings.HasPrefix(lower, want):
			starts = append(starts, cmd)
		case strings.Contains(lower, want):
			holds = append(holds, cmd)
		}
	}
	// The agent's order, with tend's last.
	slices.Reverse(starts)
	slices.Reverse(holds)
	return append(starts, holds...)
}

// completionKey handles a key while commands are listed; false leaves it to
// the prompt box.
func (a *app) completionKey(key string) bool {
	list := a.completions()
	if len(list) == 0 {
		return false
	}
	c := &a.chat
	sel := min(c.menuSel, len(list)-1)
	switch key {
	case "up", "ctrl+p":
		c.menuSel = max(sel-1, 0)
	case "down", "ctrl+n":
		c.menuSel = min(sel+1, len(list)-1)
	case "esc":
		c.dismissed = c.input.Value()
	case "tab", "enter":
		// A command typed out is sent.
		if key == "enter" && slices.ContainsFunc(list, func(cmd agentCommand) bool { return cmd.typed() == c.input.Value() }) {
			return false
		}
		c.input.SetValue(list[sel].typed() + " ")
		c.menuSel = 0
	default:
		return false
	}
	return true
}

// menuLines lists the completions above the status line.
func (a app) menuLines() []string {
	list := a.completions()
	if len(list) == 0 {
		return nil
	}
	s := a.styles
	sel := min(a.chat.menuSel, len(list)-1)
	rows := min(len(list), chatMenuRows, max(a.bodyHeight/3, 1))
	top := max(min(sel-rows/2, len(list)-rows), 0)
	width := 0
	for _, cmd := range list[top : top+rows] {
		width = max(width, len([]rune(cmd.typed())))
	}
	width = min(width, max(a.width/2, 10))
	var out []string
	for i := top; i < top+rows; i++ {
		name := fmt.Sprintf("%-*s", width, truncTail(oneLine(list[i].typed()), width, s.Glyphs.Ellipsis))
		bar, style := "  ", s.Dimmed
		if i == sel {
			bar, style = s.SelBar.Render(s.Glyphs.SelBar+" "), s.Title
		}
		out = append(out, bar+style.Render(name)+"  "+
			s.Muted.Render(truncTail(oneLine(list[i].Description), max(a.width-width-8, 10), s.Glyphs.Ellipsis)))
	}
	return out
}

// --- model and mode ---------------------------------------------------------

// chatChoice is a picker of a session's model or mode.
type chatChoice struct {
	option string // optionModel or optionMode
	picker picker[configValue]
}

func (a *app) openChatChoice(option string) {
	values := a.chat.options[option]
	if a.chat.id == 0 || len(values) == 0 {
		a.status = flash{text: "the agent has not said which " + option + "s it has", isErr: true}
		return
	}
	current := a.chat.sess.Mode
	if option == optionModel {
		current = a.chat.sess.Model
	}
	p := picker[configValue]{
		open: true, items: values, numbered: true,
		label: func(v configValue) string { return v.Name + " " + v.Value },
		sel:   max(slices.IndexFunc(values, func(v configValue) bool { return v.Value == current }), 0),
	}
	p.scroll(a.height)
	a.choice = chatChoice{option: option, picker: p}
}

func (a app) handleChatChoiceKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	action, idx := a.choice.picker.key(msg, a.height)
	switch action {
	case pickerCancel:
		a.choice = chatChoice{}
	case pickerPick:
		v, ok := a.choice.picker.at(idx)
		if !ok {
			return a, nil
		}
		option := a.choice.option
		a.choice = chatChoice{}
		if option == optionMode && v.Value != a.chat.sess.Mode &&
			(acpagent.SkipsApprovals(v.Value) || acpagent.CustomMode(v.Value)) {
			a.armMode(v)
			return a, nil
		}
		return a, a.setOption(option, v)
	}
	return a, nil
}

// armMode asks before switching to a mode in which nothing is asked, or may
// not be: it is one digit away in the picker, and what the agent then does is
// not undone.
func (a *app) armMode(v configValue) {
	name := a.valueName(optionMode, v.Value)
	title, desc := "turn approvals off? "+name, "switch: the agent will then act without asking you"
	if acpagent.CustomMode(v.Value) {
		title, desc = "switch to your profile "+name+"?", "switch: tend cannot tell what it does without asking"
	}
	a.confirm = &confirmation{
		title: title,
		desc:  desc,
		run:   func(a app) tea.Cmd { return a.setOption(optionMode, v) },
	}
	a.resize()
}

// setOption changes the session's model or mode, resuming an ended one.
func (a *app) setOption(option string, v configValue) tea.Cmd {
	gen, id, ended := a.chat.gen, a.chat.id, a.chat.sess.Status == task.SessionEnded
	var model, mode string
	if option == optionModel {
		model = v.Value
	} else {
		mode = v.Value
	}
	name := oneLine(v.Name)
	if name == "" {
		name = oneLine(v.Value)
	}
	a.status = flash{text: "changing the " + option + a.styles.Glyphs.Ellipsis}
	sessions, ctx := a.sessions, a.ctx
	return func() tea.Msg {
		msg := chatActionMsg{gen: gen, note: option + " is now " + name}
		if ended {
			if msg.err = sessions.Resume(ctx, id); msg.err != nil {
				return msg
			}
		}
		msg.err = sessions.SetOptions(ctx, id, model, mode)
		return msg
	}
}

func (a app) chatChoiceView() string {
	s := a.styles
	current := a.chat.sess.Mode
	if a.choice.option == optionModel {
		current = a.chat.sess.Model
	}
	return a.choice.picker.render(s, a.width, a.height, pickerView[configValue]{
		icon:  s.Accent.Bold(true).Render("⚡ "),
		title: s.Title.Render(a.choice.option),
		hint:  s.Muted.Render("  ⏎ or a digit picks"),
		row: func(v configValue, selected bool, w int) string {
			style := s.Dimmed
			if selected {
				style = lipgloss.NewStyle().Inherit(s.Title)
			}
			name := v.Name
			if name == "" {
				name = v.Value
			}
			mark := "  "
			if v.Value == current {
				mark = s.CheckDone.Render("✓ ")
			}
			name = truncTail(oneLine(name), max(w-2, 10), s.Glyphs.Ellipsis)
			row := mark + style.Render(name)
			if room := w - lipgloss.Width(row) - 2; room > 8 && v.Description != "" {
				row += "  " + s.Muted.Render(truncTail(oneLine(v.Description), room, s.Glyphs.Ellipsis))
			}
			return row
		},
		noMatch: "no match",
	})
}
