package runhost_test

// A fake ACP agent standing in for claude's adapter. It records
// "start|resume <session> <prompt>" on the way in and "end <session>" on the
// way out of every turn, "start" being the first of a conversation. A prompt
// may ask it to sleep (SLEEP=n) or to fail on its first turn (FAIL). Like
// claude, it cannot resume a conversation that never had a prompt.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jwstover/tend/internal/acpagent"
)

const roleAgent = "fake-agent"

type fakeClaude struct{}

func (fakeClaude) Name() string         { return "claude" }
func (fakeClaude) Title() string        { return "Claude" }
func (fakeClaude) DefaultMode() string  { return "default" }
func (fakeClaude) CanResume() bool      { return true }
func (fakeClaude) Meta() map[string]any { return nil }
func (fakeClaude) SignIn() string       { return "sign in" }

func (fakeClaude) Command(context.Context) (acpagent.Command, error) {
	self, err := os.Executable()
	return acpagent.Command{Argv: []string{self, roleAgent}, Env: os.Environ()}, err
}

var sleeps = regexp.MustCompile(`SLEEP=([0-9]+)`)

func runFakeAgent() {
	calls := os.Getenv("FAKE_CALLS")
	sessions := calls + ".sessions"
	_ = os.MkdirAll(sessions, 0o755)
	record := func(path, line string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintln(f, line)
			f.Close()
		}
	}
	var mu sync.Mutex
	send := func(m map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		m["jsonrpc"] = "2.0"
		b, _ := json.Marshal(m)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
	reply := func(id json.RawMessage, result any) { send(map[string]any{"id": id, "result": result}) }
	config := map[string]string{"model": "big", "mode": "auto"}
	options := func() []any {
		var out []any
		for _, id := range []string{"model", "mode"} {
			out = append(out, map[string]any{"id": id, "currentValue": config[id], "options": []any{}})
		}
		return out
	}
	cancelled := make(chan struct{}, 1)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<24)
	for in.Scan() {
		var m struct {
			ID     json.RawMessage
			Method string
			Params struct {
				SessionID, ConfigID, Value string
				Prompt                     []struct{ Text string }
			}
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		p := m.Params
		switch m.Method {
		case "initialize":
			reply(m.ID, map[string]any{"protocolVersion": 1})
		case "session/new":
			sid := strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
			reply(m.ID, map[string]any{"sessionId": sid, "configOptions": options()})
		case "session/resume":
			if _, err := os.Stat(filepath.Join(sessions, p.SessionID)); err != nil {
				send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32002, "message": "Resource not found"}})
				continue
			}
			reply(m.ID, map[string]any{"sessionId": p.SessionID, "configOptions": options()})
		case "session/set_config_option":
			config[p.ConfigID] = p.Value
			reply(m.ID, map[string]any{"configOptions": options()})
		case "session/prompt":
			text, _, _ := strings.Cut(p.Prompt[0].Text, "\n")
			mode := "start"
			marker := filepath.Join(sessions, p.SessionID)
			if _, err := os.Stat(marker); err == nil {
				mode = "resume"
			}
			_ = os.WriteFile(marker, nil, 0o600)
			record(calls+".otel", os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"))
			record(calls, mode+" "+p.SessionID+" "+text)
			send(map[string]any{"method": "session/update", "params": map[string]any{"update": map[string]any{
				"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "working"},
			}}})
			select {
			case <-cancelled:
			default:
			}
			go func(id json.RawMessage, sid string) {
				if n := sleeps.FindStringSubmatch(text); n != nil {
					seconds, _ := strconv.Atoi(n[1])
					select {
					case <-cancelled:
						reply(id, map[string]any{"stopReason": "cancelled"})
						return
					case <-time.After(time.Duration(seconds) * time.Second):
					}
				}
				record(calls, "end "+sid)
				send(map[string]any{"method": "_claude/sdkMessage", "params": map[string]any{"message": map[string]any{
					"type": "result", "subtype": "success", "result": "ok",
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 10},
				}}})
				stop := "end_turn"
				if mode == "start" && strings.Contains(text, "FAIL") {
					stop = "refusal"
				}
				reply(id, map[string]any{"stopReason": stop, "usage": map[string]any{"inputTokens": 1, "outputTokens": 10}})
			}(m.ID, p.SessionID)
		case "session/cancel":
			cancelled <- struct{}{}
		}
	}
}
