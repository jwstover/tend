package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// taskDefaulting maps every tool whose task argument falls back to the
// session's bound task onto that argument's name; "" marks a tool that is
// about the bound task and takes no argument for it. In an unbound
// session (`tend mcp` with no --task-id) such a call is refused unless
// the argument names a task.
var taskDefaulting = map[string]string{
	"get_current_task":       "",
	"get_current_project":    "task_id",
	"create_subtask":         "parent_id",
	"set_task_title":         "task_id",
	"update_task_body":       "task_id",
	"append_task_body":       "task_id",
	"set_task_state":         "task_id",
	"set_task_project":       "task_id",
	"move_task":              "task_id",
	"set_task_tags":          "task_id",
	"set_task_priority":      "task_id",
	"set_task_due":           "task_id",
	"set_task_dependencies":  "task_id",
	"add_task_dependency":    "task_id",
	"remove_task_dependency": "task_id",
	"list_workflow_runs":     "task_id",
	"link_branch":            "task_id",
	"unlink_branch":          "task_id",
	"list_task_branches":     "task_id",
	"create_schedule":        "task_id",
}

// requireTaskWhenUnbound is the receiving middleware of an unbound
// session: a tools/call that would default to the bound task comes back
// as a tool error saying so, rather than "task 0 not found".
func requireTaskWhenUnbound(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok && method == "tools/call" {
			if key, defaults := taskDefaulting[call.Params.Name]; defaults && !hasTaskArg(call.Params.Arguments, key) {
				msg := fmt.Sprintf("this session is not bound to a task: pass %s", key)
				if key == "" {
					msg = fmt.Sprintf("this session is not bound to a task, so %s has nothing to return: use get_task with an id", call.Params.Name)
				}
				return &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{&mcp.TextContent{Text: msg}},
				}, nil
			}
		}
		return next(ctx, method, req)
	}
}

// hasTaskArg reports whether args carries a non-null value for key.
func hasTaskArg(args json.RawMessage, key string) bool {
	if key == "" || len(args) == 0 {
		return false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return false
	}
	v, ok := m[key]
	return ok && string(v) != "null"
}
