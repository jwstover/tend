package sessionhost_test

// The session methods against the real agents. It costs a few short turns on
// the user's own logins, so it runs only when asked: build tend into a
// temporary directory, `tend agent install` both adapters with XDG_DATA_HOME
// set there, and give the binary as TEND_E2E_TEND.

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/workflow"
)

type real struct{ *rig }

func (r real) body() string {
	r.t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, r.db)
	if err != nil {
		r.t.Fatal(err)
	}
	defer s.Close()
	id, _ := strconv.ParseInt(string(r.taskID), 10, 64)
	got, err := s.GetTask(ctx, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return got.BodyMD
}

func (r real) within(what string, d time.Duration, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (r real) idle(id api.SessionID) {
	r.t.Helper()
	r.within("idle", 3*time.Minute, func() bool {
		s := r.get(id)
		var out api.ApprovalListResult
		r.must(api.MethodApprovalList, api.ApprovalListParams{SessionID: id}, &out)
		// A session still reads blocked just after its answer.
		if s.Status == api.StatusEnded || len(out.Approvals) > 0 {
			r.t.Fatalf("waiting for idle: %+v, asked %+v", s, out.Approvals)
		}
		return s.Status == api.StatusIdle
	})
}

// asked waits for a permission request and returns it with the option that
// allows the call once.
func (r real) asked(id api.SessionID) (api.Approval, string) {
	r.t.Helper()
	var out api.ApprovalListResult
	r.within("a permission request", 3*time.Minute, func() bool {
		r.must(api.MethodApprovalList, api.ApprovalListParams{SessionID: id}, &out)
		if s := r.get(id); len(out.Approvals) == 0 && (s.Status == api.StatusIdle || s.Status == api.StatusEnded) {
			r.t.Fatalf("no permission was asked: %+v", s)
		}
		return len(out.Approvals) > 0
	})
	a := out.Approvals[0]
	r.t.Logf("asked: %q %s options %+v", a.Title, a.Detail, a.Options)
	for _, o := range a.Options {
		if strings.HasPrefix(o.ID, "allow") {
			return a, o.ID
		}
	}
	r.t.Fatal("no option to allow")
	return a, ""
}

func (r real) run(id api.SessionID, file, command string) {
	r.t.Helper()
	// Codex asks only when told to. Claude, told so, asks in its reply and
	// runs nothing.
	how := "Ask for approval if it writes a file: "
	if r.get(id).Agent == workflow.AgentClaude {
		how = "Call the tool straight away, without asking me in words: "
	}
	if err := r.prompt(id, "Run exactly this one shell command, once, and then stop. "+how+command); err != nil {
		r.t.Fatal(err)
	}
}

func (r real) once(file string) {
	r.t.Helper()
	if got := r.did(file); len(got) != 1 {
		r.t.Errorf("%s ran %d times: %q", file, len(got), got)
	}
}

func TestRealAgents(t *testing.T) {
	bin := os.Getenv("TEND_E2E_TEND")
	if bin == "" {
		t.Skip("TEND_E2E_TEND is not set")
	}
	for _, c := range []struct{ agent, model, other string }{
		{"claude", "haiku", "acceptEdits"},
		{"codex", os.Getenv("TEND_E2E_CODEX_MODEL"), "workspace-write"},
	} {
		t.Run(c.agent, func(t *testing.T) {
			ctx := context.Background()
			base := &rig{t: t, db: filepath.Join(t.TempDir(), "tend.db"), cwd: t.TempDir()}
			r := real{base}
			s, err := store.Open(ctx, r.db)
			if err != nil {
				t.Fatal(err)
			}
			made, err := s.AddTask(ctx, "real agent probe")
			if err != nil {
				t.Fatal(err)
			}
			s.Close()
			r.taskID = api.TaskID(strconv.FormatInt(made.ID, 10))
			r.client, err = daemonclient.Dial(ctx, daemonclient.Options{
				DBPath: r.db, Version: "0.0.1", // never newer than the binary
				Command: func(db string) (*exec.Cmd, error) {
					return exec.Command(bin, "--db", db, "daemon"), nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = r.client.Stop(ctx)
				r.client.Close()
				if t.Failed() {
					log, _ := os.ReadFile(r.db + ".daemon.log")
					t.Logf("daemon log:\n%s", log)
				}
				m, err := holder.NewManager(r.db, nil)
				if err != nil {
					t.Fatal(err)
				}
				left, err := m.Find()
				if err != nil {
					t.Fatal(err)
				}
				for _, h := range left {
					t.Errorf("a holder was left running: %s", h.RequestID())
					if err := h.Remove(context.Background()); err != nil {
						t.Error(err)
					}
				}
			}()
			step := func(name string) { t.Logf("--- %s %s", time.Now().Format("15:04:05"), name) }

			step("start, and a tend tool that changes the task")
			var started api.SessionResult
			r.must(api.MethodSessionStart, api.SessionStartParams{
				RequestID: daemonclient.NewRequestID(), TaskID: r.taskID, Agent: c.agent, Cwd: r.cwd, Model: c.model,
				Prompt: "Call the tend tool append_task_body with the text MARK-ONE, then reply with the word ready.",
			}, &started)
			sess := started.Session
			t.Logf("session %+v", sess)
			r.idle(sess.ID)
			if !strings.Contains(r.body(), "MARK-ONE") {
				t.Errorf("body = %q", r.body())
			}

			step("approve")
			r.run(sess.ID, "count.txt", "echo run >> count.txt")
			a, allow := r.asked(sess.ID)
			if err := r.answer(a, allow); err != nil {
				t.Fatal(err)
			}
			if err := r.answer(a, allow); kindOf(err) != api.ErrAlreadyAnswered {
				t.Errorf("a second answer: %v", err)
			}
			r.idle(sess.ID)
			r.once("count.txt")

			step("interrupt")
			if err := r.prompt(sess.ID, "Without using any tool, count from 1 to 400, one number per line."); err != nil {
				t.Fatal(err)
			}
			time.Sleep(3 * time.Second)
			if err := r.act(api.MethodSessionInterrupt, sess.ID); err != nil {
				t.Fatal(err)
			}
			r.idle(sess.ID)

			step("set_options mid-turn, then interrupt")
			if err := r.prompt(sess.ID, "Without using any tool, count from 401 to 800, one number per line."); err != nil {
				t.Fatal(err)
			}
			time.Sleep(3 * time.Second)
			set := func(mode string) {
				r.must(api.MethodSessionSetOptions, api.SessionSetOptionsParams{
					RequestID: daemonclient.NewRequestID(), SessionID: sess.ID, Mode: mode,
				}, nil)
				if got := r.get(sess.ID); got.Mode != mode {
					t.Errorf("mode = %q, want %q", got.Mode, mode)
				}
			}
			set(c.other)
			if err := r.act(api.MethodSessionInterrupt, sess.ID); err != nil {
				t.Fatal(err)
			}
			r.idle(sess.ID)
			set(sess.Mode)

			step("stop, with a recap")
			if err := r.act(api.MethodSessionStop, sess.ID); err != nil {
				t.Fatal(err)
			}
			r.within("ended", 2*time.Minute, func() bool { return r.get(sess.ID).Status == api.StatusEnded })
			stopped := r.get(sess.ID)
			t.Logf("label %q error %q recaps %q", stopped.Label, stopped.Error, r.recaps())
			if len(r.recaps()) != 1 {
				t.Errorf("recaps = %q", r.recaps())
			}

			step("resume")
			if err := r.act(api.MethodSessionResume, sess.ID); err != nil {
				t.Fatal(err)
			}
			if got := r.get(sess.ID); got.AgentSessionID != sess.AgentSessionID || got.Model != sess.Model || got.Mode != sess.Mode {
				t.Errorf("resumed = %+v", got)
			}
			if err := r.prompt(sess.ID, "Call the tend tool append_task_body with the text MARK-TWO, then reply done."); err != nil {
				t.Fatal(err)
			}
			r.idle(sess.ID)
			if !strings.Contains(r.body(), "MARK-TWO") {
				t.Errorf("body = %q", r.body())
			}

			step("kill mid-reply")
			if err := r.prompt(sess.ID, "Without using any tool, write about 150 words on rivers."); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Second)
			t.Logf("status at the kill: %s", r.get(sess.ID).Status)
			r.kill()
			r.revive()
			r.idle(sess.ID)

			step("kill mid-tool")
			r.run(sess.ID, "tool.txt", "sleep 8; echo tool >> tool.txt")
			a, allow = r.asked(sess.ID)
			if err := r.answer(a, allow); err != nil {
				t.Fatal(err)
			}
			time.Sleep(3 * time.Second)
			t.Logf("status at the kill: %s, ran %q", r.get(sess.ID).Status, r.did("tool.txt"))
			r.kill()
			r.revive()
			r.idle(sess.ID)
			r.once("tool.txt")

			step("kill with a permission waiting")
			r.run(sess.ID, "perm.txt", "echo perm >> perm.txt")
			a, allow = r.asked(sess.ID)
			r.kill()
			r.revive()
			after, _ := r.asked(sess.ID)
			if after.ID != a.ID {
				t.Errorf("approval %s became %s", a.ID, after.ID)
			}
			if err := r.answer(after, allow); err != nil {
				t.Fatal(err)
			}
			r.idle(sess.ID)
			r.once("perm.txt")

			step("stop")
			if err := r.act(api.MethodSessionStop, sess.ID); err != nil {
				t.Fatal(err)
			}
			r.within("ended", 2*time.Minute, func() bool { return r.get(sess.ID).Status == api.StatusEnded })
			r.within("the holder to go", time.Minute, func() bool { return r.holders() == 0 })
			t.Logf("recaps: %q", r.recaps())
		})
	}
}

// newRealRig is a database with a task, served by the built binary.
func newRealRig(t *testing.T, bin string) real {
	t.Helper()
	ctx := context.Background()
	r := real{&rig{t: t, db: filepath.Join(t.TempDir(), "tend.db"), cwd: t.TempDir()}}
	s, err := store.Open(ctx, r.db)
	if err != nil {
		t.Fatal(err)
	}
	made, err := s.AddTask(ctx, "real agent probe")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	r.taskID = api.TaskID(strconv.FormatInt(made.ID, 10))
	r.client, err = daemonclient.Dial(ctx, daemonclient.Options{
		DBPath: r.db, Version: "0.0.1",
		Command: func(db string) (*exec.Cmd, error) { return exec.Command(bin, "--db", db, "daemon"), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = r.client.Stop(context.Background())
		r.client.Close()
		m, err := holder.NewManager(r.db, nil)
		if err != nil {
			t.Error(err)
			return
		}
		left, _ := m.Find()
		for _, h := range left {
			t.Logf("removing holder %s", h.RequestID())
			if err := h.Remove(context.Background()); err != nil {
				t.Error(err)
			}
		}
	})
	return r
}

// Claude reports a command it left running, wakes by itself when that ends,
// and hands the step off then, well after the turn it was prompted for.
func TestRealStepWakes(t *testing.T) {
	bin := os.Getenv("TEND_E2E_TEND")
	if bin == "" {
		t.Skip("TEND_E2E_TEND is not set")
	}
	r := newRealRig(t, bin)
	run := r.startStep(workflow.AgentClaude, "haiku", "bypassPermissions",
		"Use the Bash tool with run_in_background set to true to run exactly: sleep 25; date >> ran.txt\n"+
			"Then end your turn at once, without waiting, checking or calling any other tool: you will be told when the command ends. "+
			"Only then call finish_step with the outcome done and the deliverable WOKE.")
	r.within("the run to end", 3*time.Minute, func() bool {
		st := r.rig.run(run).Run.State
		return st == api.RunDone || st == api.RunFailed
	})
	got := r.rig.run(run)
	r.once("ran.txt")
	if got.Run.State != api.RunDone || got.Steps[0].Deliverable != "WOKE" {
		t.Errorf("run = %+v, steps = %+v", got.Run, got.Steps)
	}
}

// filesWith lists the files under dirs that contain secret, and counts
// those looked at.
func filesWith(secret string, dirs ...string) (found []string, looked int) {
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			if b, err := os.ReadFile(path); err == nil {
				looked++
				if bytes.Contains(b, []byte(secret)) {
					found = append(found, path)
				}
			}
			return nil
		})
	}
	return found, looked
}

// Signed out, and with an API key that is not a real one. Both use empty
// configuration directories, never the user's.
func TestRealAuth(t *testing.T) {
	bin := os.Getenv("TEND_E2E_TEND")
	if bin == "" {
		t.Skip("TEND_E2E_TEND is not set")
	}
	const key = "sk-dummy-tend-e2e-0000000000000000"
	for _, c := range []struct{ name, agent, keyVar string }{
		{"claude signed out", "claude", ""},
		{"codex signed out", "codex", ""},
		{"claude api key", "claude", "ANTHROPIC_API_KEY"},
		{"codex api key", "codex", "OPENAI_API_KEY"},
	} {
		t.Run(c.name, func(t *testing.T) {
			config := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", config)
			t.Setenv("CODEX_HOME", config)
			t.Setenv("ANTHROPIC_API_KEY", "")
			t.Setenv("OPENAI_API_KEY", "")
			os.Unsetenv("ANTHROPIC_API_KEY")
			os.Unsetenv("OPENAI_API_KEY")
			if c.keyVar != "" {
				t.Setenv(c.keyVar, key)
			}
			r := newRealRig(t, bin)
			var out api.SessionResult
			err := r.call(api.MethodSessionStart, api.SessionStartParams{
				RequestID: daemonclient.NewRequestID(), TaskID: r.taskID, Agent: c.agent, Cwd: r.cwd,
				Prompt: "Reply with the word ready.",
			}, &out)
			t.Logf("start: %v", err)
			if err == nil {
				r.within("the turn to fail", time.Minute, func() bool {
					s := r.get(out.Session.ID)
					return s.Error != "" || s.Status == api.StatusIdle
				})
				s := r.get(out.Session.ID)
				t.Logf("session: status %s error %q", s.Status, s.Error)
			}
			if c.keyVar == "" {
				return
			}
			dir := filepath.Dir(r.db)
			found, looked := filesWith(key, dir, os.Getenv("XDG_DATA_HOME"), config)
			t.Logf("looked at %d files (%d holders live) for the key; found it in %q", looked, r.holders(), found)
			if len(found) != 0 {
				t.Errorf("the key is in %q", found)
			}
		})
	}
}
