package sessionhost_test

// The session methods against a real daemon, holder and (fake) agent
// processes, so that the daemon can be killed as it would be.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/wire"
)

type rig struct {
	t      *testing.T
	db     string
	cwd    string
	taskID api.TaskID
	client *daemonclient.Client
}

// newRig is a database with one task, and a client that starts the test
// daemon. idle is how long a session may sit before it is closed.
func newRig(t *testing.T, idle string) *rig {
	t.Helper()
	t.Setenv("TEND_NO_SYSTEMD", "1")
	t.Setenv(envIdle, idle)
	ctx := context.Background()
	r := &rig{t: t, db: filepath.Join(t.TempDir(), "tend.db"), cwd: t.TempDir()}
	s, err := store.Open(ctx, r.db)
	if err != nil {
		t.Fatal(err)
	}
	made, err := s.AddTask(ctx, "a task")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	r.taskID = api.TaskID(strconv.FormatInt(made.ID, 10))
	r.client = r.dial()
	t.Cleanup(func() {
		if t.Failed() {
			log, _ := os.ReadFile(r.db + ".daemon.log")
			t.Logf("daemon log:\n%s", log)
		}
		_ = r.client.Stop(context.Background())
		r.client.Close()
		// The daemon is another process: a race it found is only in its log.
		if log, _ := os.ReadFile(r.db + ".daemon.log"); strings.Contains(string(log), "DATA RACE") {
			t.Errorf("data race in the daemon:\n%s", log)
		}
		m, err := holder.NewManager(r.db, nil)
		if err != nil {
			return
		}
		found, _ := m.Find()
		for _, h := range found {
			_ = h.Remove(context.Background())
		}
	})
	return r
}

// dial is another client of the rig's daemon.
func (r *rig) dial() *daemonclient.Client {
	r.t.Helper()
	c, err := daemonclient.Dial(context.Background(), daemonclient.Options{
		DBPath: r.db, Version: "1.0.0",
		Command: func(db string) (*exec.Cmd, error) {
			self, err := os.Executable()
			return exec.Command(self, roleDaemon, db), err
		},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { c.Close() })
	return c
}

// kill kills the daemon outright. The next call starts another.
func (r *rig) kill() {
	r.t.Helper()
	paths, err := wire.PathsFor(r.db)
	if err != nil {
		r.t.Fatal(err)
	}
	b, err := os.ReadFile(paths.Lock)
	if err != nil {
		r.t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		r.t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		r.t.Fatal(err)
	}
	r.eventually("the daemon to die", func() bool { return syscall.Kill(pid, 0) != nil })
}

// revive makes a call, which starts a daemon.
func (r *rig) revive() {
	r.t.Helper()
	r.eventually("a new daemon", func() bool {
		_, err := r.client.Status(context.Background())
		return err == nil
	})
}

func (r *rig) eventually(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (r *rig) call(method string, params, result any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return r.client.Call(ctx, method, params, result)
}

func (r *rig) must(method string, params, result any) {
	r.t.Helper()
	if err := r.call(method, params, result); err != nil {
		r.t.Fatalf("%s: %v", method, err)
	}
}

func (r *rig) start(agent, prompt string) api.Session {
	r.t.Helper()
	var out api.SessionResult
	r.must(api.MethodSessionStart, api.SessionStartParams{
		RequestID: daemonclient.NewRequestID(), TaskID: r.taskID, Agent: agent, Cwd: r.cwd, Prompt: prompt,
	}, &out)
	return out.Session
}

func (r *rig) get(id api.SessionID) api.Session {
	r.t.Helper()
	var out api.SessionResult
	r.must(api.MethodSessionGet, api.SessionGetParams{SessionID: id}, &out)
	return out.Session
}

func (r *rig) status(id api.SessionID, want api.Status) {
	r.t.Helper()
	var last api.Session
	defer func() {
		if r.t.Failed() {
			r.t.Logf("last session: %+v", last)
		}
	}()
	r.eventually("status "+string(want), func() bool {
		last = r.get(id)
		return last.Status == want
	})
}

func (r *rig) prompt(id api.SessionID, text string) error {
	return r.call(api.MethodSessionPrompt, api.SessionPromptParams{
		RequestID: daemonclient.NewRequestID(), SessionID: id, Text: text,
	}, nil)
}

func (r *rig) act(method string, id api.SessionID) error {
	return r.call(method, api.SessionActionParams{RequestID: daemonclient.NewRequestID(), SessionID: id}, nil)
}

func (r *rig) approval(id api.SessionID) api.Approval {
	r.t.Helper()
	var out api.ApprovalListResult
	r.eventually("an approval", func() bool {
		r.must(api.MethodApprovalList, api.ApprovalListParams{SessionID: id}, &out)
		return len(out.Approvals) == 1
	})
	return out.Approvals[0]
}

func (r *rig) answer(a api.Approval, option string) error {
	return r.call(api.MethodApprovalAnswer, api.ApprovalAnswerParams{
		RequestID: daemonclient.NewRequestID(), ApprovalID: a.ID, OptionID: option,
	}, nil)
}

// sent waits until the agent has been given a prompt: a session reads as
// working from the moment one is queued.
func (r *rig) sent(text string) {
	r.t.Helper()
	r.eventually("the agent to get "+text, func() bool { return slices.Contains(r.did("prompts.txt"), text) })
}

// did is what the fake agent recorded in a file.
func (r *rig) did(name string) []string { return lines(filepath.Join(r.cwd, name)) }

func (r *rig) flag(name string, on bool) {
	r.t.Helper()
	path := filepath.Join(r.cwd, name)
	if !on {
		os.Remove(path)
		return
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) holders() int {
	r.t.Helper()
	m, err := holder.NewManager(r.db, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	found, err := m.Find()
	if err != nil {
		r.t.Fatal(err)
	}
	return len(found)
}

func (r *rig) recaps() []string {
	r.t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, r.db)
	if err != nil {
		r.t.Fatal(err)
	}
	defer s.Close()
	id, _ := strconv.ParseInt(string(r.taskID), 10, 64)
	log, err := s.ListTaskLog(ctx, id)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, e := range log {
		out = append(out, e.Body)
	}
	return out
}

func kindOf(err error) api.ErrorKind {
	var e *wire.Error
	if errors.As(err, &e) && e.Data != nil {
		return e.Data.Kind
	}
	return ""
}

func want(t *testing.T, what string, got []string, lines ...string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(lines, "|") {
		t.Errorf("%s = %q, want %q", what, got, lines)
	}
}

func TestSessionLifecycle(t *testing.T) {
	for _, agent := range []string{"one", "two"} {
		t.Run(agent, func(t *testing.T) {
			r := newRig(t, "")
			sess := r.start(agent, "say hi")
			if sess.Agent != agent || sess.AgentSessionID == "" || sess.Model != "big" || sess.Mode != "ask" {
				t.Fatalf("started session = %+v", sess)
			}
			r.status(sess.ID, api.StatusIdle)
			want(t, "config", r.did("config.txt"), "model=big", "mode=ask")
			want(t, "opened", r.did("opened.txt"), "session/new mcp=1 system=true")

			// Approved.
			if err := r.prompt(sess.ID, "tool 0s"); err != nil {
				t.Fatal(err)
			}
			a := r.approval(sess.ID)
			if a.Kind != api.ApprovalPermission || a.SessionID != sess.ID || len(a.Options) != 2 || a.Title != "touch a file" {
				t.Fatalf("approval = %+v", a)
			}
			r.status(sess.ID, api.StatusBlocked)
			if err := r.prompt(sess.ID, "say again"); kindOf(err) != api.ErrBusy {
				t.Fatalf("prompt while blocked: %v", err)
			}
			if err := r.answer(a, "bogus"); kindOf(err) != api.ErrInvalid {
				t.Fatalf("a bogus option: %v", err)
			}
			if err := r.answer(a, "allow"); err != nil {
				t.Fatal(err)
			}
			err := r.answer(a, "reject")
			var rpc *wire.Error
			if !errors.As(err, &rpc) || kindOf(err) != api.ErrAlreadyAnswered || rpc.Data.Answer == nil || rpc.Data.Answer.OptionID != "allow" {
				t.Fatalf("a second answer: %v", err)
			}
			r.status(sess.ID, api.StatusIdle)
			want(t, "answers", r.did("answers.txt"), "allow")

			// Interrupted, mid-reply and with a permission waiting.
			if err := r.prompt(sess.ID, "slow 200"); err != nil {
				t.Fatal(err)
			}
			r.sent("slow 200")
			if err := r.act(api.MethodSessionInterrupt, sess.ID); err != nil {
				t.Fatal(err)
			}
			r.status(sess.ID, api.StatusIdle)
			if err := r.prompt(sess.ID, "tool 0s"); err != nil {
				t.Fatal(err)
			}
			r.approval(sess.ID)
			if err := r.act(api.MethodSessionInterrupt, sess.ID); err != nil {
				t.Fatal(err)
			}
			r.status(sess.ID, api.StatusIdle)
			want(t, "answers", r.did("answers.txt"), "allow", "cancelled")
			want(t, "ran", r.did("ran.txt"), "tool")

			// Stopped, with a recap, and resumed.
			if err := r.act(api.MethodSessionStop, sess.ID); err != nil {
				t.Fatal(err)
			}
			r.status(sess.ID, api.StatusEnded)
			r.eventually("the holder to go", func() bool { return r.holders() == 0 })
			want(t, "log", r.recaps(), "["+"Fake "+agent+"] Session recap — The fake did it.")
			if got := r.get(sess.ID); got.Label != "fake work done" || got.Error != "" || got.Can[0] != api.CanResume {
				t.Fatalf("stopped session = %+v", got)
			}
			if err := r.prompt(sess.ID, "say more"); kindOf(err) != api.ErrEnded {
				t.Fatalf("prompt after stop: %v", err)
			}
			if err := r.act(api.MethodSessionResume, sess.ID); err != nil {
				t.Fatal(err)
			}
			r.status(sess.ID, api.StatusIdle)
			want(t, "opened", r.did("opened.txt"), "session/new mcp=1 system=true", "session/resume mcp=1 system=true")
			want(t, "config", r.did("config.txt"), "model=big", "mode=ask", "model=big", "mode=ask")
			if err := r.prompt(sess.ID, "say more"); err != nil {
				t.Fatal(err)
			}
			r.status(sess.ID, api.StatusIdle)
			want(t, "prompts", r.did("prompts.txt"), "say hi", "tool 0s", "slow 200", "tool 0s", "say more")
		})
	}
}

func TestRepeatedRequestActsOnce(t *testing.T) {
	r := newRig(t, "")
	start := api.SessionStartParams{
		RequestID: daemonclient.NewRequestID(), TaskID: r.taskID, Agent: "one", Cwd: r.cwd,
	}
	var first, second api.SessionResult
	r.must(api.MethodSessionStart, start, &first)
	r.must(api.MethodSessionStart, start, &second)
	if first.Session.ID != second.Session.ID {
		t.Fatalf("two sessions: %s and %s", first.Session.ID, second.Session.ID)
	}
	p := api.SessionPromptParams{RequestID: daemonclient.NewRequestID(), SessionID: first.Session.ID, Text: "say once"}
	r.must(api.MethodSessionPrompt, p, nil)
	r.status(first.Session.ID, api.StatusIdle)
	r.must(api.MethodSessionPrompt, p, nil)
	r.status(first.Session.ID, api.StatusIdle)
	want(t, "prompts", r.did("prompts.txt"), "say once")
}

func TestUnconfirmedModeGetsNoPrompt(t *testing.T) {
	for _, flag := range []string{"lie-mode", "refuse-mode", "lie-model"} {
		t.Run(flag, func(t *testing.T) {
			r := newRig(t, "")
			r.flag(flag, true)
			err := r.call(api.MethodSessionStart, api.SessionStartParams{
				RequestID: daemonclient.NewRequestID(), TaskID: r.taskID, Agent: "one", Cwd: r.cwd,
				Model: "small", Prompt: "say no",
			}, nil)
			if err == nil {
				t.Fatal("started")
			}
			t.Log(err)
			want(t, "prompts", r.did("prompts.txt"))
			var list api.SessionListResult
			r.must(api.MethodSessionList, api.SessionListParams{}, &list)
			if len(list.Sessions) != 0 || r.holders() != 0 {
				t.Fatalf("left behind: %d sessions, %d holders", len(list.Sessions), r.holders())
			}
		})
	}
	// The same on resume, which the first prompt after an idle close does.
	t.Run("resume", func(t *testing.T) {
		r := newRig(t, "")
		sess := r.start("one", "say hi")
		r.status(sess.ID, api.StatusIdle)
		if err := r.act(api.MethodSessionStop, sess.ID); err != nil {
			t.Fatal(err)
		}
		r.status(sess.ID, api.StatusEnded)
		r.flag("lie-mode", true)
		if err := r.act(api.MethodSessionResume, sess.ID); err == nil {
			t.Fatal("resumed")
		}
		got := r.get(sess.ID)
		if got.Status != api.StatusEnded || !strings.Contains(got.Error, "did not confirm mode") {
			t.Fatalf("session = %+v", got)
		}
		want(t, "prompts", r.did("prompts.txt"), "say hi")
	})
}

func TestSignedOut(t *testing.T) {
	r := newRig(t, "")
	r.flag("signed-out", true)
	err := r.call(api.MethodSessionStart, api.SessionStartParams{
		RequestID: daemonclient.NewRequestID(), TaskID: r.taskID, Agent: "one", Cwd: r.cwd, Prompt: "say no",
	}, nil)
	if kindOf(err) != api.ErrAgentUnavailable || !strings.Contains(err.Error(), "sign in") {
		t.Fatalf("err = %v", err)
	}
	want(t, "prompts", r.did("prompts.txt"))
}

func TestSetOptions(t *testing.T) {
	r := newRig(t, "")
	sess := r.start("one", "")
	set := func(model, mode string) error {
		return r.call(api.MethodSessionSetOptions, api.SessionSetOptionsParams{
			RequestID: daemonclient.NewRequestID(), SessionID: sess.ID, Model: model, Mode: mode,
		}, nil)
	}
	if err := set("small", "yolo"); err != nil {
		t.Fatal(err)
	}
	if got := r.get(sess.ID); got.Model != "small" || got.Mode != "yolo" {
		t.Fatalf("session = %+v", got)
	}
	if err := set("", "nonsense"); kindOf(err) != api.ErrInvalid {
		t.Fatalf("a refused mode: %v", err)
	}
	if got := r.get(sess.ID); got.Mode != "yolo" || got.Status != api.StatusIdle {
		t.Fatalf("session = %+v", got)
	}
	// The model is changed first, and stays changed when the mode is refused.
	if err := set("large", "nonsense"); kindOf(err) != api.ErrInvalid {
		t.Fatalf("a refused mode: %v", err)
	}
	if got := r.get(sess.ID); got.Model != "large" || got.Mode != "yolo" {
		t.Fatalf("session after half a change = %+v", got)
	}
	r.flag("lie-mode", true)
	if err := set("", "ask"); err == nil {
		t.Fatal("an unconfirmed mode was accepted")
	}
	r.status(sess.ID, api.StatusEnded)
	want(t, "prompts", r.did("prompts.txt"))
}

func TestIdleCloseAndResumeByPrompt(t *testing.T) {
	r := newRig(t, "500ms")
	// Never prompted: nothing to resume, so a new session is made.
	sess := r.start("one", "")
	r.eventually("the idle close", func() bool { return r.holders() == 0 })
	if got := r.get(sess.ID); got.Status != api.StatusIdle {
		t.Fatalf("closed session = %+v", got)
	}
	if err := r.prompt(sess.ID, "say hi"); err != nil {
		t.Fatal(err)
	}
	r.eventually("the second close", func() bool { return r.holders() == 0 && len(r.recaps()) == 1 })
	got := r.get(sess.ID)
	if got.Status != api.StatusIdle || got.AgentSessionID == sess.AgentSessionID {
		t.Fatalf("closed session = %+v", got)
	}
	if err := r.prompt(sess.ID, "say again"); err != nil {
		t.Fatal(err)
	}
	r.eventually("the reply", func() bool { return len(r.did("prompts.txt")) == 2 })
	want(t, "opened", r.did("opened.txt"),
		"session/new mcp=1 system=true", "session/new mcp=1 system=true", "session/resume mcp=1 system=true")
	// A permission waiting keeps a session open.
	r.status(sess.ID, api.StatusIdle)
	if err := r.prompt(sess.ID, "tool 0s"); err != nil {
		t.Fatal(err)
	}
	a := r.approval(sess.ID)
	time.Sleep(1200 * time.Millisecond)
	if r.holders() != 1 {
		t.Fatal("closed with a permission waiting")
	}
	if err := r.answer(a, "allow"); err != nil {
		t.Fatal(err)
	}
}

// The recap an idle session is asked for is not activity: the session closes
// once it is in, not another idle time later.
func TestIdleCloseFollowsTheRecap(t *testing.T) {
	const idle = 3 * time.Second
	r := newRig(t, idle.String())
	r.start("one", "say hi")
	r.eventually("the recap", func() bool { return len(r.recaps()) == 1 })
	recapped := time.Now()
	r.eventually("the idle close", func() bool { return r.holders() == 0 })
	if took := time.Since(recapped); took >= idle {
		t.Errorf("closed %v after the recap", took)
	}
}

func TestKillingTheDaemon(t *testing.T) {
	t.Run("mid-start", func(t *testing.T) {
		r := newRig(t, "")
		r.flag("slow-init", true)
		start := api.SessionStartParams{
			RequestID: daemonclient.NewRequestID(), TaskID: r.taskID, Agent: "one", Cwd: r.cwd, Prompt: "say hi",
		}
		cut := make(chan error, 1)
		go func() { cut <- r.call(api.MethodSessionStart, start, nil) }()
		r.eventually("the handshake", func() bool { return len(r.did("initialize.txt")) == 1 })
		r.kill()
		<-cut //nolint:errcheck // only waits for it to end
		r.revive()
		var out api.SessionResult
		r.must(api.MethodSessionStart, start, &out)
		r.status(out.Session.ID, api.StatusIdle)
		var list api.SessionListResult
		r.must(api.MethodSessionList, api.SessionListParams{}, &list)
		if len(list.Sessions) != 1 || r.holders() != 1 {
			t.Fatalf("%d sessions, %d holders", len(list.Sessions), r.holders())
		}
		want(t, "initialized", r.did("initialize.txt"), "initialize")
		want(t, "opened", r.did("opened.txt"), "session/new mcp=1 system=true")
		want(t, "prompts", r.did("prompts.txt"), "say hi")
	})
	t.Run("mid-reply", func(t *testing.T) {
		r := newRig(t, "")
		sess := r.start("one", "slow 40")
		r.sent("slow 40")
		r.kill()
		r.revive()
		r.status(sess.ID, api.StatusIdle)
		want(t, "prompts", r.did("prompts.txt"), "slow 40")
		want(t, "ran", r.did("ran.txt"), "slow")
	})
	t.Run("turn ends with no daemon", func(t *testing.T) {
		r := newRig(t, "")
		sess := r.start("one", "slow 10")
		r.sent("slow 10")
		r.kill()
		r.eventually("the turn to end", func() bool { return len(r.did("ran.txt")) == 1 })
		time.Sleep(100 * time.Millisecond)
		r.revive()
		r.status(sess.ID, api.StatusIdle)
		want(t, "prompts", r.did("prompts.txt"), "slow 10")
	})
	t.Run("mid-tool", func(t *testing.T) {
		r := newRig(t, "")
		sess := r.start("one", "tool 1s")
		if err := r.answer(r.approval(sess.ID), "allow"); err != nil {
			t.Fatal(err)
		}
		r.eventually("the tool to start", func() bool { return len(r.did("started.txt")) == 1 })
		r.kill()
		r.revive()
		r.status(sess.ID, api.StatusIdle)
		want(t, "ran", r.did("ran.txt"), "tool")
		want(t, "answers", r.did("answers.txt"), "allow")
		want(t, "prompts", r.did("prompts.txt"), "tool 1s")
	})
	t.Run("permission waiting", func(t *testing.T) {
		r := newRig(t, "")
		sess := r.start("one", "tool 0s")
		before := r.approval(sess.ID)
		r.kill()
		r.revive()
		after := r.approval(sess.ID)
		if after.ID != before.ID {
			t.Fatalf("approval %s became %s", before.ID, after.ID)
		}
		r.status(sess.ID, api.StatusBlocked)
		want(t, "answers", r.did("answers.txt"))
		if err := r.answer(after, "allow"); err != nil {
			t.Fatal(err)
		}
		r.status(sess.ID, api.StatusIdle)
		want(t, "ran", r.did("ran.txt"), "tool")
		want(t, "prompts", r.did("prompts.txt"), "tool 0s")
	})
	t.Run("answered but not delivered", func(t *testing.T) {
		r := newRig(t, "")
		sess := r.start("one", "tool 0s")
		a := r.approval(sess.ID)
		r.kill()
		ctx := context.Background()
		s, err := store.Open(ctx, r.db)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := strconv.ParseInt(strings.TrimPrefix(string(a.ID), "p"), 10, 64)
		if _, err := s.AnswerPermission(ctx, id, "allow", ""); err != nil {
			t.Fatal(err)
		}
		s.Close()
		r.revive()
		r.status(sess.ID, api.StatusIdle)
		want(t, "answers", r.did("answers.txt"), "allow")
		want(t, "ran", r.did("ran.txt"), "tool")
	})
	t.Run("between turns and while stopping", func(t *testing.T) {
		r := newRig(t, "")
		sess := r.start("one", "say hi")
		r.status(sess.ID, api.StatusIdle)
		r.kill()
		r.revive()
		if err := r.prompt(sess.ID, "say again"); err != nil {
			t.Fatal(err)
		}
		r.status(sess.ID, api.StatusIdle)
		if err := r.act(api.MethodSessionStop, sess.ID); err != nil {
			t.Fatal(err)
		}
		r.kill()
		r.revive()
		r.status(sess.ID, api.StatusEnded)
		r.eventually("the holder to go", func() bool { return r.holders() == 0 })
		want(t, "prompts", r.did("prompts.txt"), "say hi", "say again")
		want(t, "recaps asked", r.did("recaps.txt"), "recap")
		if got := r.recaps(); len(got) != 1 {
			t.Errorf("recaps = %q", got)
		}
	})
}

func TestAgentExit(t *testing.T) {
	r := newRig(t, "")
	sess := r.start("one", "say hi")
	r.status(sess.ID, api.StatusIdle)
	if err := r.prompt(sess.ID, "exit"); err != nil {
		t.Fatal(err)
	}
	r.status(sess.ID, api.StatusEnded)
	if got := r.get(sess.ID); !strings.Contains(got.Error, "exited") {
		t.Errorf("error = %q", got.Error)
	}
	r.eventually("the holder to go", func() bool { return r.holders() == 0 })
	if err := r.act(api.MethodSessionResume, sess.ID); err != nil {
		t.Fatal(err)
	}
	r.status(sess.ID, api.StatusIdle)
}

func TestEvents(t *testing.T) {
	r := newRig(t, "")
	sess := r.start("one", "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sub, err := r.client.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.prompt(sess.ID, "tool 0s"); err != nil {
		t.Fatal(err)
	}
	var snapshot, blocked, asked bool
	for !snapshot || !blocked || !asked {
		select {
		case e, ok := <-sub.Events():
			if !ok {
				t.Fatalf("events ended: %v", sub.Err())
			}
			switch e := e.Payload.(type) {
			case api.SnapshotEvent:
				snapshot = len(e.Sessions) == 1
			case api.SessionChangedEvent:
				blocked = blocked || e.Session.Status == api.StatusBlocked
			case api.ApprovalChangedEvent:
				asked = e.Approval.Kind == api.ApprovalPermission && e.Approval.Answer == nil
			}
		case <-ctx.Done():
			t.Fatalf("snapshot %v, blocked %v, approval %v", snapshot, blocked, asked)
		}
	}
}

func TestSilentAgent(t *testing.T) {
	for _, flag := range []string{"hang-init", "hang-mode"} {
		t.Run(flag, func(t *testing.T) {
			t.Setenv(envAnswer, "1s")
			r := newRig(t, "")
			r.flag(flag, true)
			err := r.call(api.MethodSessionStart, api.SessionStartParams{
				RequestID: daemonclient.NewRequestID(), TaskID: r.taskID, Agent: "one", Cwd: r.cwd, Prompt: "say no",
			}, nil)
			if kindOf(err) != api.ErrAgentUnavailable || !strings.Contains(err.Error(), "did not get ready") {
				t.Fatalf("err = %v", err)
			}
			r.eventually("the holder to go", func() bool { return r.holders() == 0 })
			want(t, "prompts", r.did("prompts.txt"))
		})
	}
	t.Run("ignores cancel", func(t *testing.T) {
		r := newRig(t, "")
		r.flag("ignore-cancel", true)
		sess := r.start("one", "slow 1000")
		r.sent("slow 1000")
		if err := r.act(api.MethodSessionStop, sess.ID); err != nil {
			t.Fatal(err)
		}
		r.status(sess.ID, api.StatusEnded)
		r.eventually("the holder to go", func() bool { return r.holders() == 0 })
	})
	t.Run("a change it does not answer", func(t *testing.T) {
		t.Setenv(envAnswer, "4s")
		r := newRig(t, "")
		sess := r.start("one", "slow 1000")
		r.sent("slow 1000")
		r.flag("hang-mode", true)
		changed := make(chan error, 1)
		go func() {
			changed <- r.call(api.MethodSessionSetOptions, api.SessionSetOptionsParams{
				RequestID: daemonclient.NewRequestID(), SessionID: sess.ID, Mode: "yolo",
			}, nil)
		}()
		r.eventually("the change to be sent", func() bool { return len(r.did("config.txt")) == 4 })
		// Calls of one connection wait their turn: interrupt from another.
		other := r.dial()
		if err := other.Call(context.Background(), api.MethodSessionInterrupt,
			api.SessionActionParams{RequestID: daemonclient.NewRequestID(), SessionID: sess.ID}, nil); err != nil {
			t.Fatal(err)
		}
		r.eventually("the interrupt", func() bool { return len(r.did("cancels.txt")) == 1 })
		if err := <-changed; err == nil {
			t.Fatal("the change was accepted")
		}
		r.status(sess.ID, api.StatusEnded)
	})
}

func TestTwoClientsAnswerAtOnce(t *testing.T) {
	r := newRig(t, "")
	sess := r.start("one", "tool 0s")
	a := r.approval(sess.ID)
	clients := []*daemonclient.Client{r.client, r.dial()}
	options := []string{"allow", "reject"}
	errs := make([]error, len(clients))
	var wg sync.WaitGroup
	for i, c := range clients {
		wg.Go(func() {
			errs[i] = c.Call(context.Background(), api.MethodApprovalAnswer, api.ApprovalAnswerParams{
				RequestID: daemonclient.NewRequestID(), ApprovalID: a.ID, OptionID: options[i],
			}, nil)
		})
	}
	wg.Wait()
	won := 0
	if errs[0] != nil {
		won = 1
	}
	var lost *wire.Error
	if errs[won] != nil || !errors.As(errs[1-won], &lost) || lost.Data.Answer == nil ||
		lost.Data.Answer.OptionID != options[won] {
		t.Fatalf("errors = %v", errs)
	}
	r.status(sess.ID, api.StatusIdle)
	want(t, "answers", r.did("answers.txt"), options[won])
}

func TestTerminalSessionsAreListedAndLeftAlone(t *testing.T) {
	r := newRig(t, "")
	ctx := context.Background()
	s, err := store.Open(ctx, r.db)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.ParseInt(string(r.taskID), 10, 64)
	tmux, err := s.CreateSession(ctx, id, "in-tmux", r.cwd, "tmux", "tend-in-tmux")
	if err != nil {
		t.Fatal(err)
	}
	hosted, err := s.CreateHostedSession(ctx, id, "in-devhub", r.cwd, "hosted", "devhub")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	var list api.SessionListResult
	r.must(api.MethodSessionList, api.SessionListParams{TaskID: r.taskID}, &list)
	if len(list.Sessions) != 2 {
		t.Fatalf("sessions = %+v", list.Sessions)
	}
	for _, sessionID := range []int64{tmux.ID, hosted.ID} {
		sid := api.SessionID(strconv.FormatInt(sessionID, 10))
		if got := r.get(sid); got.Agent != "claude" || len(got.Can) != 0 {
			t.Errorf("session = %+v", got)
		}
		if err := r.prompt(sid, "say no"); kindOf(err) != api.ErrUnsupported {
			t.Errorf("prompt: %v", err)
		}
		if err := r.act(api.MethodSessionStop, sid); kindOf(err) != api.ErrUnsupported {
			t.Errorf("stop: %v", err)
		}
	}
}
