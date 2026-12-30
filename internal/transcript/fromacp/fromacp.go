// Package fromacp translates a holder's log of an ACP conversation into
// transcript items (tend task #333). It is a fold over the records, with no
// clock and no I/O: the same records give the same items with the same ids,
// so a daemon that replays a log knows what it has already saved.
//
// Every message in the log, in both directions, is held by some item: a
// chunk of text in an agent_text or thinking item, a tool call's updates in
// its tool_call and tool_result items, and anything else as other, with the
// message in Data. The one change made to a message is dropping the fields
// that identify the user's account from the agent's sign-in reports.
package fromacp

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/holder"
)

// The prefixes of the keys tend sends lines under that change what a turn
// is (internal/sessionhost).
const (
	keyPrompt = "p:"
	keyRecap  = "r:"
)

// Item is a translated item. At and From are for whoever saves it: a log
// has no clock, and does not say who sent a prompt.
type Item struct {
	api.TranscriptItem
	// PromptKey is the key a user message was sent under, else "".
	PromptKey string
}

// Translator translates one holder's log.
type Translator struct {
	name string // the holder's, which the ids begin with

	turn  string // the key of the prompt not yet answered
	text  *openText
	tools map[string]*tool // by the agent's tool call id
	// working are the background tasks that are the agent itself, at work
	// with no prompt open.
	working map[string]bool
}

// openText is a message the agent is still writing.
type openText struct {
	id, message string
	kind        api.TranscriptKind
	body        strings.Builder
}

type tool struct {
	id     string
	fields map[string]any  // the updates of the call, merged
	output strings.Builder // what was sent of its output in pieces
}

// New translates the log of the holder called name.
func New(name string) *Translator {
	return &Translator{name: name, tools: map[string]*tool{}, working: map[string]bool{}}
}

// message is what the translator reads of a JSON-RPC message.
type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
}

// Apply translates the next record and returns the items it completed, to
// be saved in order.
func (t *Translator) Apply(rec holder.Record) []Item {
	start := rec.Next
	if len(rec.Raw) > 0 {
		start -= int64(len(rec.Raw)) + 1
	}
	a := &apply{t: t, id: t.name + ":" + strconv.FormatInt(start, 10)}
	switch rec.Kind {
	case holder.Ended:
		a.flush()
		data, _ := json.Marshal(map[string]any{"end": rec.End})
		a.other(data)
	case holder.ToAgent:
		a.toAgent(rec.Key, rec.Data)
	case holder.FromAgent:
		a.fromAgent(rec.Data)
	default: // a kind a newer holder added
		a.other(rawOf(rec.Raw))
	}
	return a.out
}

// Partial is the message being written, as far as it has got, marked
// unsaved; false with none. Its id is the one it is saved under.
func (t *Translator) Partial() (api.TranscriptItem, bool) {
	if t.text == nil || strings.HasPrefix(t.turn, keyRecap) {
		return api.TranscriptItem{}, false
	}
	return api.TranscriptItem{ID: t.text.id, Kind: t.text.kind, Text: t.text.body.String(), Unsaved: true}, true
}

// apply is one record's translation.
type apply struct {
	t   *Translator
	id  string // the id an item begun by this record gets
	out []Item
}

func (a *apply) add(item api.TranscriptItem) { a.out = append(a.out, Item{TranscriptItem: item}) }

// other keeps a message there is no kind for.
func (a *apply) other(data json.RawMessage) {
	a.add(api.TranscriptItem{ID: a.id, Kind: api.TranscriptOther, Data: data})
}

// flush saves the message being written.
func (a *apply) flush() {
	open := a.t.text
	if open == nil {
		return
	}
	a.t.text = nil
	item := api.TranscriptItem{ID: open.id, Kind: open.kind, Text: open.body.String()}
	if strings.HasPrefix(a.t.turn, keyRecap) {
		// tend asked for this one; it is no part of the conversation.
		item.Kind, item.Data = api.TranscriptOther, json.RawMessage(`{"recap":true}`)
	}
	a.add(item)
}

func (a *apply) toAgent(key string, line []byte) {
	var m message
	if json.Unmarshal(line, &m) != nil || m.Method != "session/prompt" {
		a.other(rawOf(line))
		return
	}
	a.flush()
	a.t.turn = key
	var params struct {
		Prompt []json.RawMessage `json:"prompt"`
	}
	if !strings.HasPrefix(key, keyPrompt) || json.Unmarshal(m.Params, &params) != nil {
		a.other(rawOf(line))
		return
	}
	var text []string
	plain := true
	for _, raw := range params.Prompt {
		block, ok := textBlock(raw)
		if !ok {
			plain = false
			continue
		}
		text = append(text, block)
	}
	item := api.TranscriptItem{ID: a.id, Kind: api.TranscriptUserMessage, Text: strings.Join(text, "\n")}
	if !plain {
		item.Data = rawOf(line)
	}
	a.out = append(a.out, Item{TranscriptItem: item, PromptKey: key})
}

// textBlock is the text of a content block that is nothing but text.
func textBlock(raw json.RawMessage) (string, bool) {
	var block map[string]any
	if json.Unmarshal(raw, &block) != nil || len(block) != 2 || block["type"] != "text" {
		return "", false
	}
	text, ok := block["text"].(string)
	return text, ok
}

func (a *apply) fromAgent(line []byte) {
	var m message
	if json.Unmarshal(line, &m) != nil {
		a.other(rawOf(line))
		return
	}
	switch {
	case m.Method == "":
		a.response(m, line)
	case len(m.ID) > 0: // a request of the agent's
		if m.Method == "session/request_permission" {
			a.flush()
		}
		a.other(rawOf(line))
	case m.Method == "session/update":
		a.update(m, line)
	case m.Method == "auth/status_update" || m.Method == "_auth/status_update":
		a.other(withoutAccount(line))
	default:
		a.other(rawOf(line))
	}
}

// response ends the turn when it answers the prompt, which is also where an
// agent says what the turn cost.
func (a *apply) response(m message, line []byte) {
	var id string
	if json.Unmarshal(m.ID, &id) != nil || id == "" || id != a.t.turn {
		a.other(rawOf(line))
		return
	}
	a.flush()
	a.t.turn = ""
	var result map[string]json.RawMessage
	if json.Unmarshal(m.Result, &result) == nil && result["usage"] != nil {
		a.add(api.TranscriptItem{ID: a.id, Kind: api.TranscriptUsage, Data: rawOf(m.Result)})
		return
	}
	a.other(rawOf(line))
}

func (a *apply) update(m message, line []byte) {
	var params struct {
		Update map[string]any `json:"update"`
	}
	d := json.NewDecoder(bytes.NewReader(m.Params))
	d.UseNumber()
	if d.Decode(&params) != nil {
		a.other(rawOf(line))
		return
	}
	update := params.Update
	switch update["sessionUpdate"] {
	case "agent_message_chunk":
		a.chunk(api.TranscriptAgentText, update, line)
	case "agent_thought_chunk":
		a.chunk(api.TranscriptThinking, update, line)
	case "tool_call", "tool_call_update":
		a.tool(update, line)
	case "plan":
		// An agent sends the whole plan each time, so one item a turn.
		a.add(api.TranscriptItem{ID: a.t.name + ":plan:" + a.t.turn, Kind: api.TranscriptPlan, Data: encode(without(update, "sessionUpdate"))})
	case "async_task_spawned":
		id, _ := update["asyncTaskId"].(string)
		if update["taskType"] == "turn" {
			a.t.working[id] = true
		}
		a.other(rawOf(line))
	case "async_task_state_update":
		// What the agent said of its own accord is whole once it stops; no
		// turn ends to say so.
		id, _ := update["asyncTaskId"].(string)
		if state, _ := update["state"].(string); a.t.working[id] && state != "running" && state != "stopping" {
			delete(a.t.working, id)
			if a.t.turn == "" {
				a.flush()
			}
		}
		a.other(rawOf(line))
	case "usage_update":
		a.add(api.TranscriptItem{ID: a.t.name + ":usage:" + a.t.turn, Kind: api.TranscriptUsage, Data: encode(without(update, "sessionUpdate"))})
	default:
		a.other(rawOf(line))
	}
}

// chunk adds to the message being written, which ends when a chunk of
// another begins, a tool is called, a permission asked, or the turn ends.
func (a *apply) chunk(kind api.TranscriptKind, update map[string]any, line []byte) {
	block, ok := update["content"].(map[string]any)
	text, isText := block["text"].(string)
	if !ok || !isText || block["type"] != "text" {
		a.flush()
		a.other(rawOf(line))
		return
	}
	message, _ := update["messageId"].(string)
	if open := a.t.text; open == nil || open.kind != kind || open.message != message {
		a.flush()
		a.t.text = &openText{id: a.id, message: message, kind: kind}
	}
	a.t.text.body.WriteString(text)
}

func (a *apply) tool(update map[string]any, line []byte) {
	callID, _ := update["toolCallId"].(string)
	if callID == "" {
		a.other(rawOf(line))
		return
	}
	call := a.t.tools[callID]
	if call == nil || update["sessionUpdate"] == "tool_call" {
		a.flush()
		call = &tool{id: a.id, fields: map[string]any{}}
		a.t.tools[callID] = call
	}
	// Codex sends a command's output in pieces, which replacing would lose.
	if piece, meta, ok := outputPiece(update); ok {
		call.output.WriteString(piece)
		update = without(update, "_meta")
		if len(meta) > 0 {
			update["_meta"] = meta
		}
		// One that does not end the call is kept as it came: rewriting the
		// whole call for every piece would grow without bound.
		if status, _ := update["status"].(string); !over(status) && update["sessionUpdate"] != "tool_call" {
			a.other(rawOf(line))
			return
		}
	}
	merge(call.fields, without(update, "sessionUpdate", "toolCallId"))

	fields := call.fields
	title, _ := fields["title"].(string)
	item := api.TranscriptItem{
		ID: call.id, Kind: api.TranscriptToolCall, ToolCallID: callID, ToolName: toolName(fields), Text: title,
		Data: encode(without(fields, "rawInput", "rawOutput")),
	}
	if in, ok := fields["rawInput"]; ok {
		item.Input = encode(in)
	}
	a.add(item)

	status, _ := fields["status"].(string)
	if !over(status) {
		return
	}
	result := api.TranscriptItem{
		ID: call.id + ":result", Kind: api.TranscriptToolResult, ToolCallID: callID, ToolName: item.ToolName,
		Text: call.output.String(), Data: encode(map[string]any{"status": status}),
	}
	if out, ok := fields["rawOutput"]; ok {
		result.Output = encode(out)
	} else if out, ok := fields["content"]; ok {
		result.Output = encode(out)
	}
	a.add(result)
}

// over reports whether a status is that of a call that has ended.
func over(status string) bool { return status == "completed" || status == "failed" }

// outputPiece is the piece of output an update carries, and its _meta
// without it.
func outputPiece(update map[string]any) (piece string, rest map[string]any, ok bool) {
	meta, _ := update["_meta"].(map[string]any)
	for _, key := range []string{"terminal_output", "terminal_output_delta"} {
		output, _ := meta[key].(map[string]any)
		if data, have := output["data"].(string); have {
			return data, without(meta, key), true
		}
	}
	return "", nil, false
}

// toolName is the best name an update gives its tool: Claude says it in
// _meta, and otherwise the kind of call has to do.
func toolName(fields map[string]any) string {
	if meta, ok := fields["_meta"].(map[string]any); ok {
		if claude, ok := meta["claudeCode"].(map[string]any); ok {
			if name, ok := claude["toolName"].(string); ok {
				return name
			}
		}
	}
	if name, ok := fields["name"].(string); ok {
		return name
	}
	kind, _ := fields["kind"].(string)
	return kind
}

// merge applies an update to what is known of a call: a field it gives
// replaces, and objects are merged, since _meta comes a part at a time.
func merge(into, from map[string]any) {
	for k, v := range from {
		if v == nil {
			continue
		}
		next, isObject := v.(map[string]any)
		have, wasObject := into[k].(map[string]any)
		// An input or an output is one value, never a part of one.
		if isObject && wasObject && k != "rawInput" && k != "rawOutput" {
			merged := map[string]any{}
			merge(merged, have)
			merge(merged, next)
			into[k] = merged
			continue
		}
		into[k] = v
	}
}

func without(m map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// encode is a value read from JSON written back.
func encode(v any) json.RawMessage {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return nil
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

// rawOf is a line as an item's data: itself, or a string of it when it is
// not JSON.
func rawOf(line []byte) json.RawMessage {
	if json.Valid(line) {
		return bytes.Clone(line)
	}
	return encode(string(line))
}

// accountFields are what a sign-in report says about whose account it is.
// The holder's log is deleted partly for holding them (tend task #322,
// decision 7), and a transcript lasts as long as its task.
var accountFields = []string{"email", "organization", "organizationId", "orgId", "accountId", "account_id"}

func withoutAccount(line []byte) json.RawMessage {
	var v any
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return encode("an unreadable sign-in report")
	}
	var strip func(any)
	strip = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, k := range accountFields {
				delete(v, k)
			}
			for _, x := range v {
				strip(x)
			}
		case []any:
			for _, x := range v {
				strip(x)
			}
		}
	}
	strip(v)
	return encode(v)
}
