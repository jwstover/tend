package sessionhost

// A holder's log, folded into where the conversation with its agent stands.
// Both directions are in the log, so a daemon that replays it knows what an
// earlier one had sent and what came back.

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/jwstover/tend/internal/acp"
	"github.com/jwstover/tend/internal/holder"
)

// The keys tend sends lines under. A key is also the JSON-RPC id of a
// request, so that a response finds its request after a restart, and the
// holder drops a key it has, so that sending again is safe.
const (
	keyInit   = "init"
	keyNew    = "new"
	keyResume = "resume"
	keyModel  = "model"
	keyMode   = "mode"

	keyPrompt  = "p:" // + prompt id
	keyCancel  = "c:" // + the turn's key
	keyRecap   = "r:" // + the id of the last prompt recapped
	keyAnswer  = "a:" // + the agent's request id
	keyOption  = "o:" // + request + ":model" or ":mode"
	keyRefused = "x:" // + the agent's request id
	keyStopBg  = "b:" // + what asked for it + ":" + the background task id
)

// maxRecapText bounds what is kept of an agent's recap.
const maxRecapText = 16 << 10

type reply struct {
	result json.RawMessage
	err    *acp.Error
}

// permission is a request of the agent's that has not been answered.
type permission struct {
	rawID  json.RawMessage
	params acp.PermissionParams
}

type conversation struct {
	sent   map[string]string // key -> the value set, for a config option
	reply  map[string]reply
	config map[string]acp.ConfigOption
	// permissions are by the agent's request id.
	permissions map[string]permission
	// unsupported are its other requests, which are refused.
	unsupported map[string]json.RawMessage
	// background are the tasks the agent has left running, by id.
	background map[string]backgroundTask
	// turn is the key of the prompt the agent has not answered, "" with none.
	turn       string
	lastPrompt string // the id of the last prompt sent, for the recap's key
	text       strings.Builder
	signedOut  bool
	ended      *holder.End
	next       int64 // the log offset after the last record folded
}

func newConversation() *conversation {
	return &conversation{
		sent: map[string]string{}, reply: map[string]reply{},
		config: map[string]acp.ConfigOption{}, permissions: map[string]permission{},
		unsupported: map[string]json.RawMessage{}, background: map[string]backgroundTask{},
	}
}

type backgroundTask struct {
	turn    bool // the agent itself, working with no prompt open
	canStop bool
}

// working reports whether the agent is at work of its own accord.
func (c *conversation) working() bool {
	for _, t := range c.background {
		if t.turn {
			return true
		}
	}
	return false
}

type eventKind int

const (
	evReply       eventKind = iota + 1 // key was answered
	evPromptSent                       // the agent has been sent a turn's prompt
	evTurnDone                         // key, a turn, was answered
	evPermission                       // the agent asks, under rpcID
	evAnswered                         // the agent's request rpcID was answered
	evWithdrawn                        // the agent no longer waits for rpcID
	evConfig                           // the config options changed
	evUnsupported                      // a request of the agent's tend does not do
	evEnded                            // the session is over
	evBackground                       // what is left running changed
)

type event struct {
	kind  eventKind
	key   string
	rpcID string
}

// recapping reports whether the turn under way is tend asking for a recap.
func (c *conversation) recapping() bool { return strings.HasPrefix(c.turn, keyRecap) }

// apply folds one record in and says what it meant.
func (c *conversation) apply(rec holder.Record) []event {
	c.next = rec.Next
	switch rec.Kind {
	case holder.Ended:
		c.ended = rec.End
		return []event{{kind: evEnded}}
	case holder.ToAgent:
		return c.toAgent(rec.Key, rec.Data)
	case holder.FromAgent:
		return c.fromAgent(rec.Data)
	}
	return nil // a kind a newer holder added
}

func (c *conversation) toAgent(key string, line []byte) []event {
	m, err := acp.Parse(line)
	if err != nil {
		return nil
	}
	if m.Method == "" { // an answer to the agent
		rpcID := compact(m.ID)
		c.sent[key] = ""
		delete(c.permissions, rpcID)
		delete(c.unsupported, rpcID)
		return []event{{kind: evAnswered, key: key, rpcID: rpcID}}
	}
	value := ""
	if m.Method == acp.MethodSetConfig {
		var p acp.SetConfigParams
		_ = json.Unmarshal(m.Params, &p)
		value = p.Value
	}
	c.sent[key] = value
	if m.Method == acp.MethodPrompt {
		c.turn = key
		c.text.Reset()
		if id, ok := strings.CutPrefix(key, keyPrompt); ok {
			c.lastPrompt = id
		}
		return []event{{kind: evPromptSent, key: key}}
	}
	return nil
}

func (c *conversation) fromAgent(line []byte) []event {
	m, err := acp.Parse(line)
	if err != nil {
		return nil
	}
	switch {
	case m.Method == "": // an answer to tend
		key := m.StringID()
		if key == "" {
			return nil
		}
		c.reply[key] = reply{result: m.Result, err: m.Error}
		events := []event{{kind: evReply, key: key}}
		if m.Error == nil {
			var r acp.SetupResult
			if json.Unmarshal(m.Result, &r) == nil && len(r.ConfigOptions) > 0 {
				c.setConfig(r.ConfigOptions)
			}
		}
		if key == c.turn {
			c.turn = ""
			events = append(events, event{kind: evTurnDone, key: key})
		}
		return events
	case len(m.ID) > 0: // a request of the agent's
		rpcID := compact(m.ID)
		p := permission{rawID: m.ID}
		if m.Method != acp.MethodPermission || json.Unmarshal(m.Params, &p.params) != nil {
			c.unsupported[rpcID] = m.ID
			return []event{{kind: evUnsupported, rpcID: rpcID}}
		}
		c.permissions[rpcID] = p
		return []event{{kind: evPermission, rpcID: rpcID}}
	}
	return c.notification(m)
}

func (c *conversation) notification(m acp.Message) []event {
	switch m.Method {
	case acp.MethodAuthStatus:
		var p acp.AuthStatusParams
		if json.Unmarshal(m.Params, &p) == nil {
			c.signedOut = p.State == acp.Unauthenticated
		}
	case acp.MethodCancelRequest:
		var p acp.CancelRequestParams
		if json.Unmarshal(m.Params, &p) != nil {
			return nil
		}
		rpcID := compact(p.RequestID)
		if _, ok := c.permissions[rpcID]; ok {
			delete(c.permissions, rpcID)
			return []event{{kind: evWithdrawn, rpcID: rpcID}}
		}
	case acp.MethodUpdate:
		var p acp.UpdateParams
		if json.Unmarshal(m.Params, &p) != nil {
			return nil
		}
		u := p.Update
		switch u.SessionUpdate {
		case acp.UpdateMessageChunk:
			var content acp.Content
			if c.recapping() && c.text.Len() < maxRecapText &&
				json.Unmarshal(u.Content, &content) == nil {
				c.text.WriteString(content.Text)
			}
		case acp.UpdateTaskSpawned:
			if u.AsyncTaskID != "" {
				c.background[u.AsyncTaskID] = backgroundTask{turn: u.TaskType == acp.TaskTypeTurn, canStop: u.CanStop}
				return []event{{kind: evBackground}}
			}
		case acp.UpdateTaskState:
			if _, ok := c.background[u.AsyncTaskID]; ok && acp.TaskOver(u.State) {
				delete(c.background, u.AsyncTaskID)
				return []event{{kind: evBackground}}
			}
		case acp.UpdateMode:
			if o, ok := c.config[acp.OptionMode]; ok && u.CurrentModeID != "" && u.CurrentModeID != o.CurrentValue {
				o.CurrentValue = u.CurrentModeID
				c.config[acp.OptionMode] = o
				return []event{{kind: evConfig}}
			}
		case acp.UpdateConfig:
			if len(u.ConfigOptions) > 0 {
				c.setConfig(u.ConfigOptions)
				return []event{{kind: evConfig}}
			}
		}
	}
	return nil
}

func (c *conversation) setConfig(options []acp.ConfigOption) {
	for _, o := range options {
		c.config[o.ID] = o
	}
}

// compact is a JSON id in one form, to compare.
func compact(raw json.RawMessage) string {
	var out bytes.Buffer
	if json.Compact(&out, raw) != nil {
		return string(raw)
	}
	return out.String()
}

// setupResult reads the answer of session/new or session/resume.
func (c *conversation) setupResult(key string) (acp.SetupResult, bool) {
	var r acp.SetupResult
	rep, ok := c.reply[key]
	if !ok || rep.err != nil {
		return r, false
	}
	return r, json.Unmarshal(rep.result, &r) == nil
}

// confirmed reports whether the agent answered the setting of an option
// under key by saying the option now has the value sent.
func (c *conversation) confirmed(key, option string) bool {
	rep, ok := c.reply[key]
	if !ok || rep.err != nil {
		return false
	}
	var r acp.SetupResult
	if json.Unmarshal(rep.result, &r) != nil {
		return false
	}
	for _, o := range r.ConfigOptions {
		if o.ID == option {
			return o.CurrentValue == c.sent[key]
		}
	}
	return false
}
