// Package acp is the part of the Agent Client Protocol (version 1) that
// tend speaks to an agent: JSON-RPC 2.0 messages, one per line, on the
// agent's stdin and stdout (tend task #332). It only builds and reads
// messages: a holder owns the pipes and internal/sessionhost the
// conversation. Zero I/O, stdlib only.
package acp

import (
	"bytes"
	"encoding/json"
)

// Version is the protocol version tend speaks.
const Version = 1

// The methods tend calls, and those an agent calls or sends it.
const (
	MethodInitialize = "initialize"
	MethodNew        = "session/new"
	MethodResume     = "session/resume"
	MethodPrompt     = "session/prompt"
	MethodCancel     = "session/cancel"
	MethodSetConfig  = "session/set_config_option"

	MethodPermission    = "session/request_permission"
	MethodUpdate        = "session/update"
	MethodAuthStatus    = "auth/status_update"
	MethodCancelRequest = "$/cancel_request"
	MethodSDKMessage    = "_claude/sdkMessage"

	// MethodStopTask stops work an agent left running (AIR's asyncTasks
	// extension, which both adapters have).
	MethodStopTask = "_session/async_task/stop"
)

// The error codes tend tells apart.
const (
	CodeAuthRequired   = -32000
	CodeQuotaExceeded  = -32003
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
)

// The config options every agent has under these ids.
const (
	OptionModel = "model"
	OptionMode  = "mode"
)

// Message is a request, a response or a notification.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error is a failed request's error.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// ErrorKindRateLimit is the QuotaData.ErrorKind of a request claude's API
// refused for its rate or the account's usage.
const ErrorKindRateLimit = "rate_limit"

// QuotaData is what an error says of a usage limit: when it resets, on a
// CodeQuotaExceeded of either adapter, and claude's kind of error.
type QuotaData struct {
	ResetsAt  string `json:"resetsAt"` // RFC 3339, "" when not known
	ErrorKind string `json:"errorKind"`
}

// Parse reads one line.
func Parse(line []byte) (Message, error) {
	var m Message
	err := json.Unmarshal(line, &m)
	return m, err
}

// StringID is the id of a message tend made, "" for one it did not: an
// agent numbers its own requests.
func (m Message) StringID() string {
	var s string
	if len(m.ID) > 0 && json.Unmarshal(m.ID, &s) == nil {
		return s
	}
	return ""
}

// Request is a call of method under id.
func Request(id, method string, params any) ([]byte, error) {
	raw, _ := json.Marshal(id)
	return line(Message{ID: raw, Method: method}, params, nil)
}

// Notification is a method that is not answered.
func Notification(method string, params any) ([]byte, error) {
	return line(Message{Method: method}, params, nil)
}

// Response answers the agent's request id.
func Response(id json.RawMessage, result any) ([]byte, error) {
	return line(Message{ID: id}, nil, result)
}

// ErrorResponse refuses the agent's request id.
func ErrorResponse(id json.RawMessage, code int, message string) ([]byte, error) {
	return line(Message{ID: id, Error: &Error{Code: code, Message: message}}, nil, nil)
}

// line encodes a message as one line: JSON has no newlines of its own once
// compacted.
func line(m Message, params, result any) ([]byte, error) {
	m.JSONRPC = "2.0"
	var err error
	if params != nil {
		if m.Params, err = json.Marshal(params); err != nil {
			return nil, err
		}
	}
	if result != nil {
		if m.Result, err = json.Marshal(result); err != nil {
			return nil, err
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := json.Compact(&out, b); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Initialize are the parameters of initialize. tend offers an agent no
// files and no terminal: it works on the machine itself.
//
// It does ask to be told of commands left running after a turn, so that
// they can be stopped, and for a command's output: a client of that
// extension is sent none unless it says so.
func Initialize() any {
	return map[string]any{
		"protocolVersion": Version,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
			"_meta": map[string]any{
				"jetbrains": map[string]any{"air": map[string]any{
					"version": 1, "capabilities": []string{"asyncTasks"},
				}},
				"terminal_output_delta": true,
			},
		},
	}
}

// MCPServer is a stdio MCP server a session is given.
type MCPServer struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Env     []EnvVar `json:"env"`
}

// EnvVar is one variable of an MCPServer.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Setup are the parameters of session/new and session/resume.
type Setup struct {
	// SessionID is the session to resume; "" for a new one.
	SessionID  string         `json:"sessionId,omitempty"`
	Cwd        string         `json:"cwd"`
	MCPServers []MCPServer    `json:"mcpServers"`
	System     *SystemPrompt  `json:"systemPrompt,omitempty"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

// SystemPrompt is text added to the agent's own system prompt.
type SystemPrompt struct {
	Mode    string    `json:"mode"`
	Content []Content `json:"content"`
}

// Append is a SystemPrompt that adds text; nil for none.
func Append(text string) *SystemPrompt {
	if text == "" {
		return nil
	}
	return &SystemPrompt{Mode: "append", Content: []Content{Text(text)}}
}

// Content is a block of a prompt or a message.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Text is a text block.
func Text(s string) Content { return Content{Type: "text", Text: s} }

// PromptParams are the parameters of session/prompt.
type PromptParams struct {
	SessionID string    `json:"sessionId"`
	Prompt    []Content `json:"prompt"`
}

// CancelParams are the parameters of session/cancel.
type CancelParams struct {
	SessionID string `json:"sessionId"`
}

// SetConfigParams are the parameters of session/set_config_option.
type SetConfigParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

// ConfigOption is a setting of a session and its current value.
type ConfigOption struct {
	ID           string        `json:"id"`
	CurrentValue string        `json:"currentValue"`
	Options      []ConfigValue `json:"options"`
}

// ConfigValue is one value a ConfigOption takes.
type ConfigValue struct {
	Value string `json:"value"`
}

// Has reports whether value is one the option lists.
func (o ConfigOption) Has(value string) bool {
	for _, v := range o.Options {
		if v.Value == value {
			return true
		}
	}
	return false
}

// SetupResult is what session/new, session/resume and
// session/set_config_option answer with, each using some of it.
type SetupResult struct {
	SessionID     string         `json:"sessionId"`
	ConfigOptions []ConfigOption `json:"configOptions"`
}

// PromptResult ends a turn.
type PromptResult struct {
	StopReason string `json:"stopReason"`
}

// The stop reasons of a turn the agent ended, and of an interrupted one.
const (
	StopEndTurn   = "end_turn"
	StopCancelled = "cancelled"
)

// UpdateParams are the parameters of session/update.
type UpdateParams struct {
	Update struct {
		SessionUpdate string          `json:"sessionUpdate"`
		CurrentModeID string          `json:"currentModeId"`
		ConfigOptions []ConfigOption  `json:"configOptions"`
		Content       json.RawMessage `json:"content"`

		// Of a background task: see UpdateTaskSpawned.
		AsyncTaskID string `json:"asyncTaskId"`
		TaskType    string `json:"taskType"`
		Name        string `json:"name"`
		ToolCallID  string `json:"toolCallId"`
		State       string `json:"state"`
		CanStop     bool   `json:"canStop"`
	} `json:"update"`
}

// The session updates tend reads.
const (
	UpdateMessageChunk = "agent_message_chunk"
	UpdateToolCall     = "tool_call"
	UpdateMode         = "current_mode_update"
	UpdateConfig       = "config_option_update"
	UpdateTaskSpawned  = "async_task_spawned"
	UpdateTaskState    = "async_task_state_update"
)

// TaskTypeTurn is a background task that is the agent itself, working with
// no prompt open (Claude does, when a background command ends). Any other
// is a command.
const TaskTypeTurn = "turn"

// The states of a background task tend tells apart from one that is over.
const (
	TaskFailed  = "failed"
	TaskStopped = "stopped"
)

// TaskOver reports whether a background task in this state has ended.
func TaskOver(state string) bool { return state != "running" && state != "stopping" }

// StopTaskParams are the parameters of MethodStopTask.
type StopTaskParams struct {
	SessionID   string `json:"sessionId"`
	AsyncTaskID string `json:"asyncTaskId"`
}

// AuthStatusParams are the parameters of auth/status_update.
type AuthStatusParams struct {
	State string `json:"state"`
}

// Unauthenticated is the auth state of an agent that is not signed in.
const Unauthenticated = "unauthenticated"

// PermissionParams are the parameters of session/request_permission.
type PermissionParams struct {
	ToolCall struct {
		ToolCallID string          `json:"toolCallId"`
		Title      string          `json:"title"`
		Kind       string          `json:"kind"`
		RawInput   json.RawMessage `json:"rawInput"`
	} `json:"toolCall"`
	Options []struct {
		OptionID string `json:"optionId"`
		Name     string `json:"name"`
		Kind     string `json:"kind"`
	} `json:"options"`
}

// SDKMessageParams carry one of the messages of claude's own stream, which
// its adapter sends on when a session asks for it.
type SDKMessageParams struct {
	Message json.RawMessage `json:"message"`
}

// CancelRequestParams withdraw a request the agent made.
type CancelRequestParams struct {
	RequestID json.RawMessage `json:"requestId"`
}

// Selected answers a permission request with an option.
func Selected(optionID string) any {
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}
}

// Cancelled answers a permission request of a turn that was interrupted.
func Cancelled() any {
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
}
