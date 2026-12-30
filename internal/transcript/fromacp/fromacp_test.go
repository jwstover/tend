package fromacp_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/transcript"
	"github.com/jwstover/tend/internal/transcript/fromacp"
)

var update = flag.Bool("update", false, "rewrite the expected transcripts")

// recordings are holder logs of real sessions with Claude and Codex, the
// account's details and the user's own commands replaced.
var recordings = []string{"claude", "claude-resume", "codex", "codex-resume"}

func records(t *testing.T, log []byte) []holder.Record {
	t.Helper()
	var out []holder.Record
	var offset int64
	for line := range bytes.Lines(log) {
		offset += int64(len(line))
		rec := holder.ParseRecord(bytes.TrimSuffix(line, []byte("\n")))
		rec.Next = offset
		out = append(out, rec)
	}
	return out
}

func recording(t *testing.T, name string) []holder.Record {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".log"))
	if err != nil {
		t.Fatal(err)
	}
	return records(t, b)
}

func translate(recs []holder.Record) []api.TranscriptItem {
	tr := fromacp.New("holder")
	var out []api.TranscriptItem
	for _, rec := range recs {
		for _, item := range tr.Apply(rec) {
			out = append(out, item.TranscriptItem)
		}
	}
	return out
}

func TestRecordedSessions(t *testing.T) {
	want := []api.TranscriptKind{api.TranscriptUserMessage, api.TranscriptAgentText, api.TranscriptToolCall,
		api.TranscriptToolResult, api.TranscriptUsage, api.TranscriptOther}
	kinds := map[string]map[api.TranscriptKind]bool{}
	for _, name := range recordings {
		t.Run(name, func(t *testing.T) {
			items := translate(recording(t, name))
			got, err := transcript.Encode(items...)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", name+".jsonl")
			if *update {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			expected, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, expected) {
				t.Errorf("the translation of %s.log differs from %s (-update rewrites it)", name, path)
			}
			agent, _, _ := strings.Cut(name, "-")
			if kinds[agent] == nil {
				kinds[agent] = map[api.TranscriptKind]bool{}
			}
			for _, item := range items {
				kinds[agent][item.Kind] = true
			}
		})
	}
	for agent, have := range kinds {
		for _, k := range want {
			if !have[k] {
				t.Errorf("%s: no %s item", agent, k)
			}
		}
	}
}

// canonical is JSON in one form, without the fields that name an account.
func canonical(t *testing.T, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	var strip func(any)
	strip = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			delete(v, "email")
			delete(v, "organization")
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
	b, _ := json.Marshal(v)
	return string(b)
}

// leaves are the strings, numbers and booleans in a value.
func leaves(v any, add func(string)) {
	switch v := v.(type) {
	case map[string]any:
		for _, x := range v {
			leaves(x, add)
		}
	case []any:
		for _, x := range v {
			leaves(x, add)
		}
	case nil:
	default:
		b, _ := json.Marshal(v)
		add(string(b))
	}
}

func TestEveryMessageIsInTheTranscript(t *testing.T) {
	for _, name := range recordings {
		t.Run(name, func(t *testing.T) {
			recs := recording(t, name)
			items := translate(recs)
			data := map[string]bool{}
			texts := map[string]bool{}
			tools := map[string]map[string]bool{} // by call: every value saved of it
			for _, item := range items {
				texts[item.Text] = true
				if item.Data != nil {
					data[canonical(t, item.Data)] = true
				}
				if item.ToolCallID == "" {
					continue
				}
				if tools[item.ToolCallID] == nil {
					tools[item.ToolCallID] = map[string]bool{}
				}
				b, _ := json.Marshal(item)
				var v any
				_ = json.Unmarshal(b, &v)
				leaves(v, func(s string) { tools[item.ToolCallID][s] = true })
			}
			chunks := map[string]string{}
			for i, rec := range recs {
				if rec.Kind == holder.Ended {
					continue
				}
				var m struct {
					ID     any
					Method string
					Params struct {
						Update map[string]any
						Prompt []struct{ Text string }
					}
					Result json.RawMessage
				}
				if err := json.Unmarshal(rec.Data, &m); err != nil {
					t.Fatal(err)
				}
				u := m.Params.Update
				has := func(raw []byte) {
					if !data[canonical(t, raw)] {
						t.Errorf("record %d is not in the transcript: %.200s", i, rec.Data)
					}
				}
				rest := func() []byte {
					delete(u, "sessionUpdate")
					b, _ := json.Marshal(u)
					return b
				}
				switch {
				case rec.Kind == holder.ToAgent && m.Method == "session/prompt" && strings.HasPrefix(rec.Key, "p:"):
					if !texts[m.Params.Prompt[0].Text] {
						t.Errorf("record %d: the prompt is not in the transcript", i)
					}
				case u["sessionUpdate"] == "agent_message_chunk":
					chunks[u["messageId"].(string)] += u["content"].(map[string]any)["text"].(string)
				case u["sessionUpdate"] == "tool_call" || u["sessionUpdate"] == "tool_call_update":
					delete(u, "sessionUpdate")
					// Which terminal the output is of is the call's own id.
					if meta, ok := u["_meta"].(map[string]any); ok {
						if d, ok := meta["terminal_output_delta"].(map[string]any); ok {
							delete(d, "terminal_id")
						}
					}
					leaves(u, func(s string) {
						if !tools[u["toolCallId"].(string)][s] {
							t.Errorf("record %d: %.100s is not in the tool call's items", i, s)
						}
					})
				case u["sessionUpdate"] == "usage_update" || u["sessionUpdate"] == "plan":
					has(rest())
				case m.Method == "" && rec.Kind == holder.FromAgent && data[canonical(t, orNull(m.Result))]:
					// the end of a turn, kept as what it cost
				default:
					has(rec.Data)
				}
			}
			for id, text := range chunks {
				if !texts[text] {
					t.Errorf("the message %s is not in the transcript whole: %.100q", id, text)
				}
			}
		})
	}
}

func orNull(b json.RawMessage) []byte {
	if len(b) == 0 {
		return []byte("null")
	}
	return b
}

func TestNoAccountDetails(t *testing.T) {
	log := []byte(`< {"jsonrpc":"2.0","method":"_auth/status_update","params":{"authStatus":{"account":{"plan":"pro","email":"a@b.example","organization":"A's"}}}}` + "\n" +
		`< {"jsonrpc":"2.0","method":"auth/status_update","params":{"state":"authenticated","accounts":[{"label":"Pro","email":"a@b.example","orgId":"o-1"}]}}` + "\n")
	b, err := transcript.Encode(translate(records(t, log))...)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"a@b.example", "A's", "o-1"} {
		if bytes.Contains(b, []byte(s)) {
			t.Errorf("%q is in %s", s, b)
		}
	}
	if !bytes.Contains(b, []byte(`"plan":"pro"`)) || !bytes.Contains(b, []byte(`"state":"authenticated"`)) {
		t.Errorf("the rest of the report is gone: %s", b)
	}
}

// line is a record of an agent's session/update.
func line(update string) string {
	return `< {"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":` + update + "}}\n"
}

func chunk(kind, message, text string) string {
	return line(`{"sessionUpdate":"` + kind + `","messageId":"` + message + `","content":{"type":"text","text":"` + text + `"}}`)
}

// Neither recorded agent sent a plan or its thinking, and the rest of these
// are cases a real session comes to rarely.
func TestTranslation(t *testing.T) {
	prompt := `> p:7 {"jsonrpc":"2.0","id":"p:7","method":"session/prompt","params":{"prompt":[{"type":"text","text":"go"}]}}` + "\n"
	tests := []struct {
		name, log string
		want      []string // kind and text of each item saved, in order
	}{
		{"thinking, then text, then another message",
			prompt + chunk("agent_thought_chunk", "a", "hm ") + chunk("agent_thought_chunk", "a", "yes") +
				chunk("agent_message_chunk", "a", "one") + chunk("agent_message_chunk", "b", "two") +
				`< {"jsonrpc":"2.0","id":"p:7","result":{"stopReason":"cancelled"}}` + "\n",
			[]string{"user_message go", "thinking hm yes", "agent_text one", "agent_text two", "other "}},
		{"a plan", prompt + line(`{"sessionUpdate":"plan","entries":[{"content":"a","status":"pending"}]}`),
			[]string{"user_message go", "plan "}},
		{"a tool call ends the message before it",
			chunk("agent_message_chunk", "a", "one") + line(`{"sessionUpdate":"tool_call","toolCallId":"t","title":"ls","status":"pending"}`),
			[]string{"agent_text one", "tool_call ls"}},
		{"the end closes a message", chunk("agent_message_chunk", "a", "one") + `! {"reason":"stopped"}` + "\n",
			[]string{"agent_text one", "other "}},
		{"what is not known", "< not json\n" + "? a kind to come\n" + line(`{"sessionUpdate":"something_new","x":1}`) +
			line(`{"sessionUpdate":"agent_message_chunk","content":{"type":"image","data":"AA=="}}`),
			[]string{"other ", "other ", "other ", "other "}},
		{"a recap is not the conversation",
			`> r:7 {"jsonrpc":"2.0","id":"r:7","method":"session/prompt","params":{"prompt":[{"type":"text","text":"recap"}]}}` + "\n" +
				chunk("agent_message_chunk", "a", "LABEL: x") + `< {"jsonrpc":"2.0","id":"r:7","result":{"stopReason":"end_turn"}}` + "\n",
			[]string{"other ", "other LABEL: x", "other "}},
		{"output sent in pieces is kept piece by piece",
			line(`{"sessionUpdate":"tool_call","toolCallId":"t","title":"ls","status":"pending"}`) +
				line(`{"sessionUpdate":"tool_call_update","toolCallId":"t","_meta":{"terminal_output":{"data":"a"}}}`),
			[]string{"tool_call ls", "other "}},
		{"the output sent in pieces is in the result",
			line(`{"sessionUpdate":"tool_call","toolCallId":"t","title":"ls","status":"pending"}`) +
				line(`{"sessionUpdate":"tool_call_update","toolCallId":"t","_meta":{"terminal_output":{"data":"a"}}}`) +
				line(`{"sessionUpdate":"tool_call_update","toolCallId":"t","status":"completed","_meta":{"terminal_output_delta":{"data":"b"}}}`),
			[]string{"tool_call ls", "other ", "tool_call ls", "tool_result ab"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, item := range translate(records(t, []byte(tt.log))) {
				got = append(got, string(item.Kind)+" "+item.Text)
				if _, err := transcript.Encode(item); err != nil {
					t.Error(err)
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("items = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPartialText(t *testing.T) {
	tr := fromacp.New("holder")
	recs := records(t, []byte(chunk("agent_message_chunk", "a", "one ")+chunk("agent_message_chunk", "a", "two")+`! {"reason":"stopped"}`+"\n"))
	tr.Apply(recs[0])
	first, ok := tr.Partial()
	tr.Apply(recs[1])
	second, _ := tr.Partial()
	saved := tr.Apply(recs[2])
	if !ok || !first.Unsaved || first.Text != "one " || second.Text != "one two" || first.ID != second.ID {
		t.Errorf("partials = %+v, %+v", first, second)
	}
	if len(saved) == 0 || saved[0].ID != first.ID || saved[0].Unsaved || !reflect.DeepEqual(saved[0].Text, "one two") {
		t.Errorf("saved = %+v", saved)
	}
	if _, ok := tr.Partial(); ok {
		t.Error("a partial is left after the message was saved")
	}
}

// What an agent says of its own accord is saved when it stops: no turn ends
// to say so.
func TestAutonomousTextIsSaved(t *testing.T) {
	task := func(kind, state string) string {
		if state == "" {
			return line(`{"sessionUpdate":"async_task_spawned","asyncTaskId":"a","taskType":"` + kind + `"}`)
		}
		return line(`{"sessionUpdate":"async_task_state_update","asyncTaskId":"a","state":"` + state + `"}`)
	}
	for _, tc := range []struct {
		kind  string
		saved bool
	}{{"turn", true}, {"shell", false}} {
		var log strings.Builder
		for _, l := range []string{task(tc.kind, ""), chunk("agent_message_chunk", "", "on my own"), task(tc.kind, "completed")} {
			log.WriteString(l)
		}
		saved := slices.ContainsFunc(translate(records(t, []byte(log.String()))), func(i api.TranscriptItem) bool {
			return i.Kind == api.TranscriptAgentText
		})
		if saved != tc.saved {
			t.Errorf("after a %s task, saved = %v", tc.kind, saved)
		}
	}
}
