package tui

// Stand-ins for the daemon's sessions and this machine's agents.

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/transcript"
)

var testSessions = &fakeSessions{}

var testAgents = &fakeAgents{}

func init() {
	openSessions = func(string) SessionControl { return testSessions }
	machineAgents = testAgents
	chatArmDelay = 0
}

type fakeSessions struct {
	mu sync.Mutex
	s  *store.Store
	// err, when set, is every change's answer.
	err   error
	calls []string
	// lines is each session's transcript; the stream ends after it.
	lines map[int64][]api.TranscriptItem
	// from is the offset each Follow began at.
	from []int64
}

func resetSessions(s *store.Store) {
	testSessions.mu.Lock()
	defer testSessions.mu.Unlock()
	testSessions.s, testSessions.err, testSessions.calls, testSessions.from = s, nil, nil, nil
	testSessions.lines = map[int64][]api.TranscriptItem{}
	*testAgents = fakeAgents{}
}

func (f *fakeSessions) note(call string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	return f.err
}

func (f *fakeSessions) made() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeSessions) say(id int64, items ...api.TranscriptItem) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines[id] = append(f.lines[id], items...)
}

func (f *fakeSessions) Start(ctx context.Context, taskID int64, agent, cwd string) (int64, error) {
	if err := f.note("start " + agent + " " + cwd); err != nil {
		return 0, err
	}
	sess, err := f.s.CreateAgentSession(ctx, task.Session{
		TaskID: taskID, ExternalID: "ext-new", Cwd: cwd, Label: "new chat", Agent: agent,
		Mode: "default", Holder: "h", Status: task.SessionIdle,
	}, "s-new", nil)
	return sess.ID, err
}

func (f *fakeSessions) Prompt(_ context.Context, id int64, text string) error {
	return f.note("prompt " + strconv.FormatInt(id, 10) + " " + text)
}

func (f *fakeSessions) Resume(context.Context, int64) error    { return f.note("resume") }
func (f *fakeSessions) Interrupt(context.Context, int64) error { return f.note("interrupt") }
func (f *fakeSessions) Stop(context.Context, int64) error      { return f.note("stop") }
func (f *fakeSessions) Close() error                           { return nil }
func (f *fakeSessions) SetOptions(_ context.Context, _ int64, model, mode string) error {
	return f.note("set model=" + model + " mode=" + mode)
}

func (f *fakeSessions) StopBackground(context.Context, int64) error {
	return f.note("stop background")
}

func (f *fakeSessions) Answer(ctx context.Context, permission int64, option string) error {
	if err := f.note("answer " + option); err != nil {
		return err
	}
	_, err := f.s.AnswerPermission(ctx, permission, option, "")
	return err
}

// Follow writes what the session has said since conv's offset and ends.
func (f *fakeSessions) Follow(_ context.Context, id int64, conv *transcript.Conversation, changed func()) error {
	f.mu.Lock()
	var all []byte
	for _, it := range f.lines[id] {
		b, err := json.Marshal(it)
		if err != nil {
			f.mu.Unlock()
			return err
		}
		all = append(append(all, b...), '\n')
	}
	f.from = append(f.from, conv.Offset())
	f.mu.Unlock()
	if from := conv.Offset(); from < int64(len(all)) {
		_, _ = conv.Write(all[from:])
		changed()
	}
	return nil
}

type fakeAgents struct {
	install   string
	checkErr  error
	installed []string
}

func (f *fakeAgents) Agents() []agentChoice {
	return []agentChoice{{name: "claude", title: "Claude"}, {name: "codex", title: "Codex"}}
}

func (f *fakeAgents) Check(context.Context, string) (string, error) { return f.install, f.checkErr }

func (f *fakeAgents) Install(_ context.Context, name string) (string, error) {
	f.installed = append(f.installed, name)
	f.install = ""
	return "", nil
}
