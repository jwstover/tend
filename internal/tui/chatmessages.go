package tui

// What the chat view reads out of the transcript's other items, which hold
// the agent's messages as they came: what it left running, what a command
// has written so far, and the requests it made. Each is parsed once, since
// an other item never changes.

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/jwstover/tend/internal/acp"
	"github.com/jwstover/tend/internal/api"
)

// chatMessage is what one other item said, as far as the view cares.
type chatMessage struct {
	update string // the session update, "" for any other message

	task, name, state, toolCall string // of a background task
	taskType                    string

	piece string // of a command's output

	commands []agentCommand // nil unless the message lists them
	options  []configOption // models and modes, in any message with them
}

func parseChatMessage(data json.RawMessage) (m chatMessage) {
	var msg struct {
		Result struct {
			ConfigOptions []configOption `json:"configOptions"`
		} `json:"result"`
		Params struct {
			Update struct {
				Commands      []agentCommand `json:"availableCommands"`
				ConfigOptions []configOption `json:"configOptions"`
				SessionUpdate string         `json:"sessionUpdate"`
				AsyncTaskID   string         `json:"asyncTaskId"`
				Name          string         `json:"name"`
				TaskType      string         `json:"taskType"`
				State         string         `json:"state"`
				ToolCallID    string         `json:"toolCallId"`
				Meta          struct {
					Whole struct {
						Data string `json:"data"`
					} `json:"terminal_output"`
					Delta struct {
						Data string `json:"data"`
					} `json:"terminal_output_delta"`
				} `json:"_meta"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &msg) != nil {
		return m
	}
	u := msg.Params.Update
	return chatMessage{
		update: u.SessionUpdate, task: u.AsyncTaskID, name: u.Name, taskType: u.TaskType,
		state: u.State, toolCall: u.ToolCallID, piece: u.Meta.Delta.Data + u.Meta.Whole.Data,
		commands: u.Commands, options: append(msg.Result.ConfigOptions, u.ConfigOptions...),
	}
}

// runningTask is something the agent has left running.
type runningTask struct {
	id, name, toolCall string
	turn               bool // the agent itself, at work with no prompt open
}

// fromHolder reports whether an item is from the agent process the session
// has now. What an earlier one left running went with it.
func fromHolder(it api.TranscriptItem, holder string) bool {
	rest, ok := strings.CutPrefix(it.ID, holder)
	return holder != "" && ok && (strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "."))
}

// message parses an other item, once.
func (c *chatCache) message(it api.TranscriptItem) chatMessage {
	m, ok := c.messages[it.ID]
	if !ok {
		m = parseChatMessage(it.Data)
		c.messages[it.ID] = m
	}
	return m
}

// running is what is still running, oldest first, and the tool calls whose
// command was stopped.
func (c *chatCache) running(items []api.TranscriptItem, holder string) (tasks []runningTask, stopped map[string]bool) {
	stopped = map[string]bool{}
	calls := map[string]string{} // task id to its tool call
	for _, it := range items {
		if it.Kind != api.TranscriptOther {
			continue
		}
		switch m := c.message(it); m.update {
		case acp.UpdateTaskSpawned:
			calls[m.task] = m.toolCall
			if fromHolder(it, holder) {
				tasks = append(tasks, runningTask{id: m.task, name: m.name, toolCall: m.toolCall, turn: m.taskType == acp.TaskTypeTurn})
			}
		case acp.UpdateTaskState:
			if !acp.TaskOver(m.state) {
				continue
			}
			if m.state == "stopped" {
				stopped[calls[m.task]] = true
			}
			tasks = slices.DeleteFunc(tasks, func(t runningTask) bool { return t.id == m.task })
		}
	}
	delete(stopped, "")
	return tasks, stopped
}
