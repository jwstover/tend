package workflow

import (
	"fmt"
	"strconv"
	"strings"
)

// The exact tool ids a step's session sees for the step tools registered
// by `tend mcp --step-run-id`: the MCP server is named "tend" in the
// per-session --mcp-config, and Claude Code exposes a server's tools as
// mcp__<server>__<tool>. Spelled out in full so a session whose tool list
// is deferred can load them by name rather than guess.
const (
	FinishStepTool      = "mcp__tend__finish_step"
	GetWorkflowStepTool = "mcp__tend__get_workflow_step"
	// LinkBranchTool records a task <-> branch link (tend task #793); the
	// step prompt asks for it right after a branch is created.
	LinkBranchTool = "mcp__tend__link_branch"
)

// FallbackAllowed reports whether a step that exits without calling
// finish_step may still be settled from its final text as a "done"
// deliverable. That is safe only when done is the one outcome the step
// can have: no edges at all (the end of a linear workflow) or a single
// done edge. A step that routes anything else -- approve/reject, a
// verdict, a choice -- must hand off through finish_step, because a
// guessed "done" would silently take an edge the agent never chose, or
// end the run with the verdict lost.
func FallbackAllowed(outcomes []string) bool {
	switch len(outcomes) {
	case 0:
		return true
	case 1:
		return outcomes[0] == OutcomeDone
	}
	return false
}

// HandoffContext is what StepSystemPrompt needs to tell an agent where it
// is and how it must finish: the workflow and step names, the iteration,
// and the outcomes finish_step accepts (the step's edge outcomes, or
// just done when it has none -- the same set get_workflow_step reports).
type HandoffContext struct {
	// TaskID is the task the run is bound to; the block's Tend-Task commit
	// trailer instruction names it. Zero leaves that instruction out.
	TaskID    int64
	Workflow  string
	Step      string
	Iteration int64
	Outcomes  []string
	// Agent is the step's agent; "" for claude.
	Agent string
}

// StepSystemPrompt is the block the runner appends to claude's system
// prompt (--append-system-prompt) for every agent step, so the hand-off
// contract does not depend on each prompt_md author remembering to spell
// it out. It names the step, the run's dependence on finish_step, the
// exact tool ids, and the allowed outcomes; and it says the tool does not
// end the session, since a model that expects it to may stall waiting.
// Pure text assembly, no I/O, so it is testable and the block that ran
// can be recorded on the step run verbatim.
func StepSystemPrompt(h HandoffContext) string {
	outcomes := h.Outcomes
	if len(outcomes) == 0 {
		outcomes = []string{OutcomeDone}
	}
	var sb strings.Builder
	finish, get, link, hint := FinishStepTool, GetWorkflowStepTool, LinkBranchTool, deferredToolsHint
	if AgentOrDefault(h.Agent) != AgentClaude {
		// Only claude names a server's tools mcp__<server>__<tool>.
		finish, get, link = "`finish_step` of the `tend` MCP server", "`get_workflow_step`", "`link_branch`"
		hint = ""
	}
	fmt.Fprintf(&sb, "You are executing step %q of the tend workflow %q (iteration %s) as a headless session driven by tend's workflow runner.\n\n",
		h.Step, h.Workflow, strconv.FormatInt(h.Iteration, 10))
	fmt.Fprintf(&sb, "The run cannot continue until you call the MCP tool %s with `outcome` set to one of: %s. ",
		finish, quoteAll(outcomes))
	sb.WriteString("Pass what the next step should receive as `deliverable` (a PR link, a summary, a review verdict with its reasons). ")
	fmt.Fprintf(&sb, "Call %s first if you need this step's input, feedback, or outcomes.\n\n", get)
	if hint != "" {
		sb.WriteString(hint)
		sb.WriteString("\n\n")
	}
	fmt.Fprintf(&sb, "%s does not end your session; call it once, when the work is done, then finish your turn normally. ", finish)
	sb.WriteString("Do not skip it, and do not substitute a shell command or a message for it: a step that exits without calling it is treated as not having done its job.\n\n")
	sb.WriteString(branchLinkRule(link, h.TaskID))
	sb.WriteString("\n\n")
	sb.WriteString(dbWriteRule)
	return sb.String()
}

// branchLinkRule asks a step to record the branches it creates and to mark
// its commits with the task's id, so the diff views can find the work.
func branchLinkRule(tool string, taskID int64) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "When you create a git branch (or a GitButler branch with `but branch new`) for this task's work, call %s with its name. ", tool)
	if taskID != 0 {
		fmt.Fprintf(&sb, "End the commit messages for this task's work with a `Tend-Task: %d` trailer.", taskID)
	}
	return strings.TrimSpace(sb.String())
}

// dbWriteRule closes the way a step with bypassPermissions was seen to
// route around the MCP surface (tend task #252, the Complete Breakdown dry
// run): needing to edit one table inside a large task body, the Ship step
// found no tool for it, read tend.db's schema with sqlite3, and ran an
// UPDATE on the tasks table itself. The write happened to be correct, but
// nothing checked it and no event recorded it. The tools are the one
// write path; a step that cannot express an edit through them stops and
// says so in its deliverable instead.
const dbWriteRule = "tend's MCP tools are the only way to read or change tend's tasks and workflows from this session. " +
	"Never open, copy or write tend's SQLite database (tend.db) with sqlite3, a script or any other means, " +
	"even to make an edit the tools cannot express: put what you could not record into your deliverable instead."

// deferredToolsHint covers the one way a session with many MCP servers
// has been seen to miss the hand-off (tend task #197, haiku): tend's
// tools are deferred behind a tool search, the model loads them, and
// then searches again and again instead of calling what it loaded. The
// tool ids are exact, so one load is enough, and the hint says so.
const deferredToolsHint = "These tool ids are exact. If they are not in your tool list yet, load them once by name " +
	"(a deferred-tool search for `select:" + FinishStepTool + "," + GetWorkflowStepTool + "," + LinkBranchTool + "`); " +
	"a search result that lists a tool means it is now callable, so call it directly. Never search for the same tool twice."

// NudgePrompt is the one follow-up turn the runner sends to a step's
// session when it exited without calling finish_step. Short, because the
// session already holds the step and its work; it only has to name what
// is missing and what is allowed.
func NudgePrompt(step string, outcomes []string) string {
	if len(outcomes) == 0 {
		outcomes = []string{OutcomeDone}
	}
	return fmt.Sprintf("Your previous turn ended without handing off step %q: the workflow run is stopped until you call the MCP tool %s "+
		"with `outcome` set to one of %s and the step's result as `deliverable`. Call it now with the verdict you already reached, "+
		"then finish your turn. Do not redo the work. %s",
		step, FinishStepTool, quoteAll(outcomes), deferredToolsHint)
}

// RetryPrompt is the turn sent to a failed step's existing session when
// the user retries the run (runner.Retry without a fresh start): the
// session already holds the step and whatever it did, so it only has to
// learn that the run stopped, why, and that the hand-off still stands.
// reason is the failure the runner recorded on the run (workflow.Run.Error);
// it is quoted back so an agent that ended without finish_step, hit a
// denied tool call, or reported an error knows which of those to fix
// rather than redoing the step from the top.
func RetryPrompt(step, reason string, outcomes []string) string {
	if len(outcomes) == 0 {
		outcomes = []string{OutcomeDone}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "The workflow run failed at step %q and has been retried. The runner recorded the failure as: %s\n\n",
		step, strings.TrimSpace(reason))
	sb.WriteString("Review where you left off, fix what caused the failure, and complete the step as originally instructed. ")
	fmt.Fprintf(&sb, "Then hand off by calling the MCP tool %s with `outcome` set to one of %s and the step's result as `deliverable`; ",
		FinishStepTool, quoteAll(outcomes))
	sb.WriteString("do not end your turn without it. ")
	sb.WriteString(deferredToolsHint)
	return sb.String()
}

// quoteAll renders outcomes as `"approve", "reject"`.
func quoteAll(outcomes []string) string {
	q := make([]string, 0, len(outcomes))
	for _, o := range outcomes {
		q = append(q, strconv.Quote(o))
	}
	return strings.Join(q, ", ")
}
