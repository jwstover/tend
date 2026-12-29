package tui

// Starting a chat session from a task: the agent, its adapter (installed on
// first use, after asking), the directory, then session.start. The chat view
// opens at once and fills in when the agent is ready.

import (
	"fmt"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// chatStart is a session being asked for.
type chatStart struct {
	taskID      int64
	label       string // the task's title
	agent       string
	defaultCwd  string
	agentPicker picker[agentChoice]
}

type (
	// chatCheckedMsg is what stands in the way of running the agent.
	chatCheckedMsg struct {
		install string
		err     error
	}
	chatInstalledMsg struct {
		log string
		err error
	}
	chatStartedMsg struct {
		gen int
		id  int64
		err error
	}
)

func (a *app) openAgentPicker(taskID int64, label, defaultCwd string) {
	a.cs = chatStart{taskID: taskID, label: label, defaultCwd: defaultCwd}
	a.cs.agentPicker = picker[agentChoice]{
		open: true, items: machineAgents.Agents(), numbered: true,
		label: func(c agentChoice) string { return c.title },
	}
}

func (a app) handleAgentPickerKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	action, idx := a.cs.agentPicker.key(msg, a.height)
	switch action {
	case pickerCancel:
		a.cs = chatStart{}
	case pickerPick:
		choice, ok := a.cs.agentPicker.at(idx)
		if !ok {
			return a, nil
		}
		a.cs.agent = choice.name
		a.cs.agentPicker = picker[agentChoice]{}
		a.status = flash{text: "checking " + choice.title + a.styles.Glyphs.Ellipsis}
		return a, a.checkAgentCmd(choice.name)
	}
	return a, nil
}

func (a app) checkAgentCmd(name string) tea.Cmd {
	return func() tea.Msg {
		install, err := machineAgents.Check(a.ctx, name)
		return chatCheckedMsg{install: install, err: err}
	}
}

func (a *app) applyChatChecked(msg chatCheckedMsg) tea.Cmd {
	switch {
	case msg.err != nil:
		a.status = flash{text: msg.err.Error(), isErr: true}
		a.cs = chatStart{}
		return nil
	case msg.install != "":
		name := a.cs.agent
		a.confirm = &confirmation{
			title: fmt.Sprintf("%s needs %s, which is not installed. Install it with npm?", agentTitle(name), msg.install),
			desc:  "install into tend's data folder",
			run: func(a app) tea.Cmd {
				return tea.Batch(
					func() tea.Msg {
						return statusMsg{text: "installing " + msg.install + a.styles.Glyphs.Ellipsis}
					},
					func() tea.Msg {
						log, err := machineAgents.Install(a.ctx, name)
						return chatInstalledMsg{log: log, err: err}
					})
			},
		}
		a.resize()
		return nil
	}
	return a.openChatCwdPrompt()
}

func (a *app) applyChatInstalled(msg chatInstalledMsg) tea.Cmd {
	if msg.err != nil {
		text := "install failed: " + msg.err.Error()
		if msg.log != "" {
			text += " — see " + tildePath(msg.log)
		}
		a.status = flash{text: text, isErr: true}
		a.cs = chatStart{}
		return nil
	}
	a.status = flash{kind: flashAdd, text: "installed"}
	// Check again: the agent itself may still be missing. Not while the
	// user is typing somewhere else, though.
	if a.inputBusy() || a.mode == modeChat || a.cs.agent == "" {
		a.status = flash{kind: flashAdd, text: "adapter installed — r starts the session"}
		return nil
	}
	return a.checkAgentCmd(a.cs.agent)
}

func (a *app) openChatCwdPrompt() tea.Cmd {
	if a.cs.agent == "" || a.inputBusy() {
		return nil
	}
	a.status = flash{}
	cmd := a.openPrompt(promptChatCwd,
		fmt.Sprintf("cwd for %s on #%d: ", agentTitle(a.cs.agent), a.cs.taskID), a.cs.taskID)
	a.prompt.SetValue(a.cs.defaultCwd)
	a.prompt.CursorEnd()
	return cmd
}

// startChat opens the view and asks for the session.
func (a *app) startChat(cwd string) tea.Cmd {
	taskID, agent := a.cs.taskID, a.cs.agent
	a.cs = chatStart{}
	focus := a.enterChat(0, taskID, agent)
	gen := a.chat.gen
	sessions, ctx := a.sessions, a.ctx
	return tea.Batch(focus, func() tea.Msg {
		id, err := sessions.Start(ctx, taskID, agent, cwd)
		return chatStartedMsg{gen: gen, id: id, err: err}
	})
}

func (a *app) applyChatStarted(msg chatStartedMsg) tea.Cmd {
	if msg.gen != a.chat.gen || a.mode != modeChat {
		// The view was left while the agent came up.
		if msg.err != nil {
			a.status = flash{text: "the session did not start: " + msg.err.Error(), isErr: true}
			return nil
		}
		a.status = flash{kind: flashAdd, text: "the session is ready — r on its task opens it"}
		return a.reloadCmd()
	}
	if msg.err != nil {
		a.chat.problem = "the session did not start: " + msg.err.Error()
		return nil
	}
	a.chat.id = msg.id
	return tea.Batch(a.loadChatSession(), a.startChatFollow())
}

func (a app) agentPickerView() string {
	s := a.styles
	return a.cs.agentPicker.render(s, a.width, a.height, pickerView[agentChoice]{
		icon:  s.Accent.Bold(true).Render("⚡ "),
		title: s.Title.Render("chat with — ") + s.Dimmed.Render(truncTail(a.cs.label, max(a.width-30, 10), s.Glyphs.Ellipsis)),
		hint:  s.Muted.Render("  ⏎ or a digit picks"),
		row: func(c agentChoice, selected bool, _ int) string {
			style := s.Dimmed
			if selected {
				style = lipgloss.NewStyle().Inherit(s.Title)
			}
			return style.Render(c.title)
		},
		noMatch: "no matching agents",
	})
}
