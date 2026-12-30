package tui

import (
	"fmt"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/workflow"
)

// Running a workflow on a task: the `w` key. The daemon drives the run;
// the TUI only asks for it and gets the terminal straight back. Watching
// the run is `v` (runview.go).
//
// The flow is three messages long, each produced by a Cmd so the store is
// never touched from Update:
//
//  1. `w` lists the workflows (workflowsForRunMsg) and opens a picker in
//     the session/project picker mould.
//  2. Picking one checks it can run at all -- it has steps, every step's
//     prompt renders, the agents they run on can be run (offering to
//     install a missing adapter) -- (workflowRunReadyMsg), then
//     prompts for a cwd, defaulting to the task's most recent session
//     directory like a plain launch does.
//  3. Submitting the cwd sends run.start (workflowRunStartedMsg).

// workflowRunRequest is the validated intent to run one workflow on one
// task.
type workflowRunRequest struct {
	t task.Task
	w workflow.Workflow
}

// loadWorkflowsForRun fetches the workflows to choose from, off the
// update loop, and opens the picker once loaded.
func (a app) loadWorkflowsForRun(t task.Task) tea.Cmd {
	return func() tea.Msg {
		wfs, err := a.store.ListWorkflows(a.ctx)
		if err != nil {
			return errMsg{err}
		}
		return workflowsForRunMsg{t: t, workflows: wfs}
	}
}

// openWorkflowRunPicker arms the picker. With no workflows there is
// nothing to choose, so it says where to make one instead.
func (a *app) openWorkflowRunPicker(msg workflowsForRunMsg) tea.Cmd {
	if len(msg.workflows) == 0 {
		a.status = flash{text: "no workflows yet — press W to create one"}
		return nil
	}
	a.wfRunPickerTask = msg.t
	a.wfRunPicker = picker[workflow.Workflow]{
		open: true, items: msg.workflows, numbered: true,
		label: func(w workflow.Workflow) string { return w.Name },
	}
	return nil
}

func (a *app) closeWorkflowRunPicker() {
	a.wfRunPickerTask = task.Task{}
	a.wfRunPicker = picker[workflow.Workflow]{}
}

// handleWorkflowRunPickerKey owns the keyboard while the picker is open:
// type to filter, arrows or ctrl-n/ctrl-p move, a digit picks that
// visible row directly, Enter picks the highlight, esc dismisses.
func (a app) handleWorkflowRunPickerKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	t := a.wfRunPickerTask
	action, idx := a.wfRunPicker.key(msg, a.height)
	switch action {
	case pickerCancel:
		a.closeWorkflowRunPicker()
		return a, nil
	case pickerPick:
		w, ok := a.wfRunPicker.at(idx)
		a.closeWorkflowRunPicker()
		if !ok {
			return a, nil
		}
		return a, a.checkWorkflowRunnableCmd(t, w)
	}
	return a, nil
}

// checkWorkflowRunnableCmd decides whether the picked workflow can run
// before anything is written: it needs at least one step, every step's
// prompt must render (the run would fail on the same error, but here a typo
// reads as an authoring problem rather than a failed run), and each step's
// agent must be there. Anything missing is refused with a flash that names
// it, so the picker never leads to a half-made run. The task's sessions are
// loaded alongside to seed the cwd prompt.
func (a app) checkWorkflowRunnableCmd(t task.Task, w workflow.Workflow) tea.Cmd {
	return func() tea.Msg {
		steps, err := a.store.ListSteps(a.ctx, w.ID)
		if err != nil {
			return errMsg{err}
		}
		if len(steps) == 0 {
			return statusMsg{isErr: true, text: fmt.Sprintf("%s has no steps — press W to add one", w.Name)}
		}
		checked := map[string]bool{}
		for _, st := range steps {
			if st.Kind == workflow.StepGate && st.PromptMD == "" {
				continue
			}
			if err := workflow.ValidatePrompt(st.PromptMD); err != nil {
				return statusMsg{isErr: true, text: fmt.Sprintf("%s / %s: %v", w.Name, st.Name, err)}
			}
			name := workflow.AgentOrDefault(st.Agent)
			if st.Kind == workflow.StepGate || checked[name] {
				continue
			}
			checked[name] = true
			install, err := machineAgents.Check(a.ctx, name)
			if err != nil {
				return statusMsg{isErr: true, text: fmt.Sprintf("%s / %s: %v", w.Name, st.Name, err)}
			}
			if install != "" {
				return workflowAgentMissingMsg{t: t, w: w, name: name, install: install}
			}
		}
		sessions, err := a.store.ListSessionsForTask(a.ctx, t.ID)
		if err != nil {
			return errMsg{err}
		}
		return workflowRunReadyMsg{
			req:        workflowRunRequest{t: t, w: w},
			defaultCwd: a.defaultCwd(sessions, t.ProjectID),
		}
	}
}

// offerWorkflowAdapter asks to install the adapter a step needs, then checks
// the workflow again.
func (a *app) offerWorkflowAdapter(msg workflowAgentMissingMsg) {
	if a.inputBusy() {
		a.status = flash{isErr: true, text: msg.install + " is not installed: press w again to install it"}
		return
	}
	a.confirm = &confirmation{
		title: fmt.Sprintf("%s needs %s, which is not installed. Install it with npm?", agentTitle(msg.name), msg.install),
		desc:  "install into tend's data folder",
		run: func(a app) tea.Cmd {
			return tea.Batch(
				statusCmd(flash{text: "installing " + msg.install + a.styles.Glyphs.Ellipsis}),
				func() tea.Msg {
					log, err := machineAgents.Install(a.ctx, msg.name)
					if err != nil {
						text := "install failed: " + err.Error()
						if log != "" {
							text += " — see " + tildePath(log)
						}
						return statusMsg{isErr: true, text: text}
					}
					return a.checkWorkflowRunnableCmd(msg.t, msg.w)()
				})
		},
	}
	a.resize()
}

// openWorkflowCwdPrompt collects the working directory for the run,
// prefilled with the best guess so enter alone accepts it. The request
// waits in wfRunPending until the prompt is submitted or dismissed.
func (a *app) openWorkflowCwdPrompt(msg workflowRunReadyMsg) tea.Cmd {
	req := msg.req
	a.wfRunPending = &req
	cmd := a.openPrompt(promptWorkflowCwd,
		fmt.Sprintf("cwd to run %s on #%d: ", req.w.Name, req.t.ID), req.t.ID)
	a.prompt.SetValue(msg.defaultCwd)
	a.prompt.CursorEnd()
	return cmd
}

// startWorkflowRunCmd asks the daemon to start the run.
func (a app) startWorkflowRunCmd(req workflowRunRequest, cwd string) tea.Cmd {
	return func() tea.Msg {
		id, err := a.runs.Start(a.ctx, req.w.ID, req.t.ID, cwd)
		if err != nil {
			return errMsg{err}
		}
		run, err := a.store.GetRun(a.ctx, id)
		if err != nil {
			return errMsg{err}
		}
		return workflowRunStartedMsg{req: req, run: run}
	}
}

// workflowRunPickerView renders the chooser box in the parent picker's
// mould: a title naming the task, a divider, the filter prompt, then the
// numbered matching workflows with their step counts.
func (a app) workflowRunPickerView() string {
	s := a.styles
	title := truncTail(a.wfRunPickerTask.Title, max(a.width-30, 10), s.Glyphs.Ellipsis)
	return a.wfRunPicker.render(s, a.width, a.height, pickerView[workflow.Workflow]{
		icon:  s.Accent.Bold(true).Render("⚡ "),
		title: s.Title.Render("run workflow on ") + s.Dimmed.Render(title),
		hint:  s.Muted.Render("  type to filter, ⏎ or a digit picks"),
		row: func(wf workflow.Workflow, selected bool, w int) string {
			meta := fmt.Sprintf("%d steps", wf.StepCount)
			switch wf.StepCount {
			case 0:
				meta = "no steps"
			case 1:
				meta = "1 step"
			}
			if selected {
				return s.Title.Render(wf.Name) + "  " + s.Muted.Render(meta)
			}
			return s.Dimmed.Render(wf.Name) + "  " + s.Muted.Render(meta)
		},
		noMatch: "no matching workflows",
	})
}
