package sessionhost_test

// A fake ACP agent, and the roles this test binary plays when the daemon,
// a holder or an agent is started from it.
//
// The fake is steered by the prompt's first word and by files in its
// working directory, where it also records what it was asked to do.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/daemon"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/runhost"
	"github.com/jwstover/tend/internal/sessionhost"
	"github.com/jwstover/tend/internal/store"
)

const (
	roleAgent  = "fake-agent"
	roleDaemon = "fake-daemon"
	envIdle    = "TEND_TEST_IDLE"
	envAnswer  = "TEND_TEST_ANSWER"
	envGone    = "TEND_TEST_GONE"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		var err error
		switch os.Args[1] {
		case "hold":
			err = holder.Run(os.Args[2])
		case roleAgent:
			runFake()
		case roleDaemon:
			err = runDaemon(context.Background(), os.Args[2])
		default:
			os.Exit(m.Run())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, os.Args[1]+":", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type fakeAgent struct{ name string }

func (f fakeAgent) Name() string       { return f.name }
func (f fakeAgent) Title() string      { return "Fake " + f.name }
func (fakeAgent) DefaultMode() string  { return "ask" }
func (fakeAgent) CanResume() bool      { return true }
func (fakeAgent) Meta() map[string]any { return nil }
func (f fakeAgent) SignIn() string     { return f.name + " is not signed in: sign in" }

func (f fakeAgent) Command(context.Context) (acpagent.Command, error) {
	self, err := os.Executable()
	// A test makes the agent's program go missing by naming a file.
	if gone := os.Getenv(envGone); gone != "" && flag(gone) {
		self = gone + "/no-such-agent"
	}
	return acpagent.Command{Argv: []string{self, roleAgent}}, err
}

// runDaemon is the daemon as cmd/tend wires it, with the fake agents.
func runDaemon(ctx context.Context, dbPath string) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	idle, _ := time.ParseDuration(os.Getenv(envIdle))
	answer, _ := time.ParseDuration(os.Getenv(envAnswer))
	sessions := sessionhost.New(sessionhost.Config{
		Agents:    map[string]acpagent.Agent{"one": fakeAgent{"one"}, "two": fakeAgent{"two"}},
		Logger:    log,
		IdleAfter: idle,
		Tick:      100 * time.Millisecond,

		AnswerTimeout: answer,
		StopTimeout:   time.Second,

		BackgroundSettle: time.Second,
		Notify: func(_ context.Context, _ int64, asked string) {
			_ = os.WriteFile(dbPath+".notified", []byte(asked), 0o600)
		},
	})
	runs := runhost.New(sessions.Steps(), log)
	return daemon.Run(ctx, sessions.Options(runs.Options(daemon.Options{
		DBPath: dbPath, Version: "1.0.0", Logger: log, PollInterval: 50 * time.Millisecond,
		Open: func(ctx context.Context, dbPath string) (daemon.Database, error) {
			s, err := store.Open(ctx, dbPath)
			if err != nil {
				return daemon.Database{}, err
			}
			w, err := s.Watch(ctx)
			if err != nil {
				return daemon.Database{}, err
			}
			m, err := holder.NewManager(dbPath, log)
			if err != nil {
				return daemon.Database{}, err
			}
			found, err := m.Recover(ctx)
			if err != nil {
				return daemon.Database{}, err
			}
			sessions.Attach(s, dbPath, m, found)
			runs.Attach(s)
			return daemon.Database{Changes: w, Requests: s, Close: func() error {
				sessions.Close()
				return errors.Join(w.Close(), s.Close())
			}}, nil
		},
	})))
}

// ---- the agent -------------------------------------------------------------

type rpc struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   any             `json:"error,omitempty"`
}

type fake struct {
	mu        sync.Mutex
	out       *bufio.Writer
	config    map[string]string
	session   string
	answers   chan string // the outcome of a permission request
	cancelled chan struct{}
	asked     int
}

func runFake() {
	f := &fake{
		out: bufio.NewWriter(os.Stdout), config: map[string]string{"model": "big", "mode": "auto"},
		answers: make(chan string, 8), cancelled: make(chan struct{}, 8),
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<24)
	for in.Scan() {
		var m struct {
			ID     json.RawMessage
			Method string
			Params struct {
				SessionID, ConfigID, Value string
				Prompt                     []struct{ Text string }
				MCPServers                 []struct{ Name string }
				AsyncTaskID                string
				SystemPrompt               json.RawMessage
			}
			Result struct {
				Outcome struct{ Outcome, OptionID string }
			}
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		p := m.Params
		switch m.Method {
		case "": // the answer to a permission request
			answer := m.Result.Outcome.OptionID
			if answer == "" {
				answer = m.Result.Outcome.Outcome
			}
			record("answers.txt", answer)
			f.answers <- answer
		case "initialize":
			record("initialize.txt", "initialize")
			if flag("slow-init") {
				time.Sleep(time.Second)
			}
			if flag("hang-init") {
				continue
			}
			f.reply(m.ID, map[string]any{"protocolVersion": 1})
		case "session/new", "session/resume":
			record("opened.txt", m.Method+" mcp="+strconv.Itoa(len(p.MCPServers))+" system="+strconv.FormatBool(len(p.SystemPrompt) > 0))
			if flag("signed-out") {
				f.send(rpc{Method: "auth/status_update", Params: json.RawMessage(`{"state":"unauthenticated"}`)})
			}
			if m.Method == "session/new" {
				f.session = fmt.Sprintf("fake-%d-%d", os.Getpid(), time.Now().UnixNano())
			} else {
				if !slices.Contains(lines("kept.txt"), p.SessionID) {
					f.send(rpc{ID: m.ID, Error: map[string]any{"code": -32002, "message": "Resource not found"}})
					continue
				}
				f.session = p.SessionID
			}
			f.reply(m.ID, map[string]any{"sessionId": f.session, "configOptions": f.options()})
		case "session/set_config_option":
			record("config.txt", p.ConfigID+"="+p.Value)
			if flag("hang-" + p.ConfigID) {
				continue
			}
			switch {
			case flag("refuse-"+p.ConfigID) || p.Value == "nonsense":
				f.send(rpc{ID: m.ID, Error: map[string]any{"code": -32602, "message": "Invalid value"}})
				continue
			case !flag("lie-" + p.ConfigID):
				f.config[p.ConfigID] = p.Value
			}
			f.reply(m.ID, map[string]any{"configOptions": f.options()})
		case "session/prompt":
			text := p.Prompt[0].Text
			record("kept.txt", p.SessionID)
			if strings.HasPrefix(text, "Respond in exactly") {
				record("recaps.txt", "recap")
				f.chunk("LABEL: fake work done\nRECAP: The fake did it.")
				f.reply(m.ID, map[string]any{"stopReason": "end_turn"})
				continue
			}
			record("prompts.txt", text)
			for len(f.cancelled) > 0 {
				<-f.cancelled
			}
			go f.turn(m.ID, text)
		case "_session/async_task/stop":
			// Looked at before the ask is recorded, which the test waits
			// for before it takes the flag away.
			refuse := flag("refuse-stop")
			record("stops.txt", p.AsyncTaskID)
			if refuse {
				f.reply(m.ID, map[string]any{"stopped": false})
				continue
			}
			f.update(map[string]any{"sessionUpdate": "async_task_state_update", "asyncTaskId": p.AsyncTaskID, "state": "stopped"})
			f.reply(m.ID, map[string]any{"stopped": true})
		case "session/cancel":
			record("cancels.txt", "cancel")
			if flag("ignore-cancel") {
				continue
			}
			f.cancelled <- struct{}{}
		}
	}
}

// turn answers one prompt: "say", "slow N" (N chunks, then a line in
// ran.txt), "tool" (asks first), "exit".
func (f *fake) turn(id json.RawMessage, text string) {
	word, rest, _ := strings.Cut(text, " ")
	stop := "end_turn"
	switch word {
	case "background": // leaves a command running after the turn
		f.spawn("bg-1", "shell")
		f.chunk("left it running")
	case "wakes": // waits for a command it left running, then works on by itself
		f.spawn("bg-1", "shell")
		f.chunk("waiting for it")
		f.reply(id, map[string]any{"stopReason": stop})
		for !flag("bg-done") {
			if flag("die") {
				os.Exit(3)
			}
			if slices.Contains(lines("stops.txt"), "bg-1") {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		f.update(map[string]any{"sessionUpdate": "async_task_state_update", "asyncTaskId": "bg-1", "state": "completed"})
		record("ended.txt", "bg-1")
		time.Sleep(400 * time.Millisecond) // longer than the runner looks
		for flag("late") {
			time.Sleep(20 * time.Millisecond)
		}
		f.spawn("turn-1", "turn")
		f.chunk("it is over: ")
		record("woke.txt", "woke")
		for !flag("done") {
			if flag("die") {
				os.Exit(3)
			}
			if slices.Contains(lines("stops.txt"), "turn-1") {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		f.chunk(rest)
		state := "completed"
		if rest == "fail" {
			state = "failed"
		}
		f.update(map[string]any{"sessionUpdate": "async_task_state_update", "asyncTaskId": "turn-1", "state": state})
		return
	case "autonomous": // works on after the turn, and asks
		f.reply(id, map[string]any{"stopReason": stop})
		time.Sleep(200 * time.Millisecond)
		f.spawn("turn-1", "turn")
		f.chunk("on my own ")
		f.send(rpc{ID: json.RawMessage(`99`), Method: "session/request_permission", Params: json.RawMessage(
			`{"toolCall":{"toolCallId":"a","title":"by itself"},"options":[{"optionId":"allow","name":"Yes","kind":"allow_once"}]}`)})
		<-f.answers
		for !flag("done") {
			time.Sleep(20 * time.Millisecond)
		}
		f.update(map[string]any{"sessionUpdate": "async_task_state_update", "asyncTaskId": "turn-1", "state": "completed"})
		return
	case "limited": // refused once, with the error data given
		record("limited.txt", text)
		f.send(rpc{ID: id, Error: map[string]any{"code": -32003, "message": "limit reached", "data": json.RawMessage(rest)}})
		return
	case "exit":
		os.Exit(3)
	case "slow":
		n, _ := strconv.Atoi(rest)
		for i := range n {
			f.chunk(strconv.Itoa(i) + " ")
			select {
			case <-f.cancelled:
				f.reply(id, map[string]any{"stopReason": "cancelled"})
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		record("ran.txt", "slow")
	case "tool":
		f.mu.Lock()
		n := f.asked
		f.asked++
		f.mu.Unlock()
		f.send(rpc{ID: json.RawMessage(strconv.Itoa(n)), Method: "session/request_permission", Params: json.RawMessage(
			`{"toolCall":{"toolCallId":"t","title":"touch a file","rawInput":{"command":"touch"}},` +
				`"options":[{"optionId":"allow","name":"Yes","kind":"allow_once"},{"optionId":"reject","name":"No","kind":"reject_once"}]}`)})
		answer := <-f.answers
		switch answer {
		case "allow":
			wait, _ := time.ParseDuration(rest)
			record("started.txt", "tool")
			time.Sleep(wait)
			record("ran.txt", "tool")
		case "cancelled":
			stop = "cancelled"
		}
	case "mix": // N messages in two chunks, each followed by a tool call
		n, _ := strconv.Atoi(rest)
		for i := range n {
			k := strconv.Itoa(i)
			f.piece("m"+k, "a"+k+" ")
			time.Sleep(10 * time.Millisecond)
			f.piece("m"+k, "b"+k)
			f.update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c", "title": "call " + k,
				"status": "pending", "rawInput": map[string]any{"n": i}})
			time.Sleep(10 * time.Millisecond)
			f.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "c", "status": "completed",
				"rawOutput": "did " + k})
		}
	default:
		f.chunk("you said " + text)
	}
	f.reply(id, map[string]any{"stopReason": stop})
}

func (f *fake) options() []any {
	option := func(id string, values ...string) map[string]any {
		var list []any
		for _, v := range values {
			list = append(list, map[string]any{"value": v})
		}
		return map[string]any{"id": id, "currentValue": f.config[id], "options": list}
	}
	return []any{option("model", "big", "small"), option("mode", "ask", "auto", "yolo")}
}

func (f *fake) chunk(text string) { f.piece("", text) }

// piece is part of the message called id.
func (f *fake) piece(id, text string) {
	u := map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}
	if id != "" {
		u["messageId"] = id
	}
	f.update(u)
}

func (f *fake) update(u map[string]any) {
	params, _ := json.Marshal(map[string]any{"update": u})
	f.send(rpc{Method: "session/update", Params: params})
}

func (f *fake) spawn(id, kind string) {
	f.update(map[string]any{"sessionUpdate": "async_task_spawned", "asyncTaskId": id, "taskType": kind,
		"name": "a " + kind, "canStop": true, "toolCallId": "t-" + id})
}

func (f *fake) reply(id json.RawMessage, result any) { f.send(rpc{ID: id, Result: result}) }

func (f *fake) send(m rpc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m.JSONRPC = "2.0"
	b, _ := json.Marshal(m)
	_, _ = f.out.Write(append(b, '\n'))
	_ = f.out.Flush()
}

func record(name, line string) {
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

func lines(path string) []string {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func flag(name string) bool {
	_, err := os.Stat(name)
	return err == nil
}
