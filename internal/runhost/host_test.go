package runhost_test

// The daemon's workflow side as a real process: this test binary started
// again with envDB set, and a shell script standing in for claude that
// records every invocation, so that a step done twice shows even when it
// stays on one step run row. Every case runs with systemd scopes, where
// there are any, and without.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemon"
	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/runhost"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/unit"
	"github.com/jwstover/tend/internal/wire"
	"github.com/jwstover/tend/internal/workflow"
)

const envDB = "TEND_TEST_RUNHOST_DB"

func TestMain(m *testing.M) {
	if db := os.Getenv(envDB); db != "" {
		if err := serve(db); err != nil {
			slog.Error("daemon", "err", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func serve(db string) error {
	steps := &runner.ProcExec{}
	host := runhost.New(steps, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	return daemon.Run(context.Background(), host.Options(daemon.Options{
		DBPath: db, Version: "test", PollInterval: 30 * time.Millisecond,
		Open: func(ctx context.Context, path string) (daemon.Database, error) {
			s, err := store.Open(ctx, path)
			if err != nil {
				return daemon.Database{}, err
			}
			w, err := s.Watch(ctx)
			if err != nil {
				return daemon.Database{}, err
			}
			steps.DBPath = path
			host.Attach(s)
			return daemon.Database{Changes: w, Requests: s, Close: func() error {
				return errors.Join(w.Close(), s.Close())
			}}, nil
		},
	}))
}

// fakeClaude records "start|resume <session> <prompt>" on the way in and
// "end <session>" on the way out. A prompt may ask it to sleep (SLEEP=n)
// or to fail on its first turn (FAIL). Like claude, it cannot resume a
// session that was never started.
const fakeClaude = `#!/bin/sh
mode=start; sid=
while [ $# -gt 1 ]; do
  case "$1" in
    --session-id) sid=$2; shift ;;
    --resume) sid=$2; mode=resume; shift ;;
  esac
  shift
done
prompt=$(printf '%s' "$1" | head -1)
mkdir -p "$FAKE_CALLS.sessions"
if [ "$mode" = resume ] && [ ! -e "$FAKE_CALLS.sessions/$sid" ]; then
  echo '{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0,"startup_failure_reason":"resume_target_not_found"}'
  exit 1
fi
: > "$FAKE_CALLS.sessions/$sid"
echo "$OTEL_EXPORTER_OTLP_LOGS_ENDPOINT" >> "$FAKE_CALLS.otel"
echo "$mode $sid $prompt" >> "$FAKE_CALLS"
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"working"}]}}'
n=$(printf '%s' "$prompt" | sed -n 's/.*SLEEP=\([0-9]*\).*/\1/p')
[ -n "$n" ] && sleep "$n"
echo "end $sid" >> "$FAKE_CALLS"
err=false
case "$mode $prompt" in start*FAIL*) err=true ;; esac
echo "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":$err,\"result\":\"ok\",\"session_id\":\"$sid\",\"usage\":{\"input_tokens\":1,\"output_tokens\":10}}"
`

type env struct {
	t      *testing.T
	ctx    context.Context
	scoped bool
	db     string
	calls  string
	s      *store.Store
	cmd    *exec.Cmd
	runs   *daemonclient.Runs
	log    string
}

// each runs fn with scopes and without.
func each(t *testing.T, fn func(t *testing.T, e *env)) {
	for _, scoped := range []bool{true, false} {
		name := "no systemd"
		if scoped {
			name = "scopes"
		}
		t.Run(name, func(t *testing.T) {
			if scoped && !unit.Available() {
				t.Skip("no systemd user manager")
			}
			fn(t, newEnv(t, scoped))
		})
	}
}

func newEnv(t *testing.T, scoped bool) *env {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(fakeClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	e := &env{
		t: t, ctx: context.Background(), scoped: scoped,
		db: filepath.Join(dir, "tend.db"), calls: filepath.Join(dir, "calls"), log: filepath.Join(dir, "daemon.log"),
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_CALLS", e.calls)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	// Run ids here collide with real ones, so never the real tmux server.
	t.Setenv("TMUX_TMPDIR", dir)
	t.Setenv("TEND_NO_SYSTEMD", map[bool]string{true: "", false: "1"}[scoped])
	s, err := store.Open(e.ctx, e.db)
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	e.runs = daemonclient.NewRuns(daemonclient.Options{DBPath: e.db, Version: "test", NoStart: true})
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(e.log)
			t.Logf("daemon log:\n%s", b)
			t.Logf("claude calls:\n%s", strings.Join(e.lines(), "\n"))
		}
		e.runs.Close()
		e.kill()
		for _, l := range (&runner.ProcExec{DBPath: e.db}).Leftovers() {
			(&runner.ProcExec{DBPath: e.db}).Stop(l.LogPath)
		}
		s.Close()
	})
	return e
}

func (e *env) start() {
	e.t.Helper()
	log, err := os.OpenFile(e.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		e.t.Fatal(err)
	}
	defer log.Close()
	e.cmd = exec.Command(os.Args[0])
	e.cmd.Env = append(os.Environ(), envDB+"="+e.db)
	e.cmd.Stdout, e.cmd.Stderr = log, log
	e.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := e.cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	paths, err := wire.PathsFor(e.db)
	if err != nil {
		e.t.Fatal(err)
	}
	e.wait("the daemon to listen", func() bool {
		c, err := wire.Dial(paths)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
	e.runs.Close()
}

// kill is kill -9 of the daemon.
func (e *env) kill() {
	if e.cmd == nil {
		return
	}
	_ = e.cmd.Process.Kill()
	_ = e.cmd.Wait()
	e.cmd = nil
}

// stop is a SIGTERM, as daemon.stop and a restart end it.
func (e *env) stop() {
	_ = e.cmd.Process.Signal(syscall.SIGTERM)
	_ = e.cmd.Wait()
	e.cmd = nil
}

func (e *env) wait(what string, ok func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// workflow makes a workflow of linear steps; a step named gate* is a gate.
func (e *env) workflow(steps ...[2]string) (workflow.Workflow, int64) {
	e.t.Helper()
	tk, err := e.s.AddTask(e.ctx, "task")
	if err != nil {
		e.t.Fatal(err)
	}
	wf, err := e.s.CreateWorkflow(e.ctx, "wf", "")
	if err != nil {
		e.t.Fatal(err)
	}
	var prev int64
	for _, def := range steps {
		kind := workflow.StepAgent
		if strings.HasPrefix(def[0], "gate") {
			kind = workflow.StepGate
		}
		st, err := e.s.AddStep(e.ctx, wf.ID, def[0], kind)
		if err != nil {
			e.t.Fatal(err)
		}
		if err := e.s.SetStepPrompt(e.ctx, st.ID, def[1]); err != nil {
			e.t.Fatal(err)
		}
		if prev != 0 {
			outcome := "done"
			if strings.HasPrefix(prevName(steps, def[0]), "gate") {
				outcome = "approve"
			}
			if _, err := e.s.SetEdge(e.ctx, prev, outcome, st.ID, nil); err != nil {
				e.t.Fatal(err)
			}
		}
		prev = st.ID
	}
	return wf, tk.ID
}

func prevName(steps [][2]string, name string) string {
	for i := 1; i < len(steps); i++ {
		if steps[i][0] == name {
			return steps[i-1][0]
		}
	}
	return ""
}

func (e *env) run(steps ...[2]string) int64 {
	e.t.Helper()
	wf, taskID := e.workflow(steps...)
	id, err := e.runs.Start(e.ctx, wf.ID, taskID, e.t.TempDir())
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) get(id int64) workflow.Run {
	e.t.Helper()
	run, err := e.s.GetRun(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return run
}

func (e *env) state(id int64, st workflow.RunState) {
	e.t.Helper()
	e.wait("run to be "+string(st), func() bool { return e.get(id).State == st })
}

func (e *env) stepRuns(id int64) []workflow.StepRun {
	e.t.Helper()
	srs, err := e.s.ListStepRunsForRun(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return srs
}

func (e *env) lines() []string {
	b, _ := os.ReadFile(e.calls)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// invocations is each claude process as "mode prompt-word".
func (e *env) invocations() []string {
	var out []string
	for _, l := range e.lines() {
		f := strings.Fields(l)
		if len(f) >= 3 && f[0] != "end" {
			out = append(out, f[0]+" "+f[2])
		}
	}
	return out
}

func (e *env) called(n int) {
	e.t.Helper()
	e.wait("claude to be called", func() bool { return len(e.invocations()) >= n })
}

func (e *env) want(invocations ...string) {
	e.t.Helper()
	if got := e.invocations(); strings.Join(got, "; ") != strings.Join(invocations, "; ") {
		e.t.Errorf("claude was run as [%s], want [%s]", strings.Join(got, "; "), strings.Join(invocations, "; "))
	}
}

// wantUsage checks that every step run's tokens cover each result in its log
// once, however many daemons saw it.
func (e *env) wantUsage(id int64) {
	e.t.Helper()
	for _, sr := range e.stepRuns(id) {
		b, _ := os.ReadFile(sr.LogPath)
		n := int64(strings.Count(string(b), `"input_tokens":1,`))
		if sr.Usage.Input != n || sr.Usage.Output != 10*n {
			e.t.Errorf("step run %d: usage = %+v after %d results", sr.ID, sr.Usage, n)
		}
	}
}

func (e *env) wantStepRuns(id int64, n int) {
	e.t.Helper()
	e.wantUsage(id)
	if got := len(e.stepRuns(id)); got != n {
		e.t.Errorf("step runs = %d, want %d", got, n)
	}
}

var (
	slowA = [2]string{"a", "A SLEEP=3"}
	stepB = [2]string{"b", "B"}
)

// resumed is what follows a step interrupted by a daemon's death: nothing
// where its scope carried on, and a resume of its session where not.
func (e *env) resumed(before, after []string) []string {
	out := append([]string(nil), before...)
	if !e.scoped {
		out = append(out, "resume The")
	}
	return append(out, after...)
}

// Steps the daemon runs report to its telemetry receiver, whatever the
// daemon's own environment says.
func TestStepTelemetryReachesTheDatabase(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://127.0.0.1:1/elsewhere")
		e.start()
		id := e.run(slowA)
		e.called(1)
		b, err := os.ReadFile(e.calls + ".otel")
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Post(strings.TrimSpace(string(b)), "application/json", strings.NewReader(
			`{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"attributes":[{"key":"event.name","value":{"stringValue":"api_request"}}]}]}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		evs, err := e.s.ListStepRunEvents(e.ctx, e.stepRuns(id)[0].ID)
		if err != nil || len(evs) != 1 || evs[0].Name != "api_request" {
			t.Errorf("POST = %s; events = %+v, %v", resp.Status, evs, err)
		}
		e.state(id, workflow.RunDone)
	})
}

func TestKillDuringStep(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.start()
		id := e.run(slowA, stepB)
		e.called(1)
		e.kill()
		e.start()
		e.state(id, workflow.RunDone)
		e.want(e.resumed([]string{"start A"}, []string{"start B"})...)
		e.wantStepRuns(id, 2)
	})
}

func TestStepFinishesWhileDaemonIsDown(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		if !e.scoped {
			t.Skip("without a scope the orphan is stopped by the next daemon")
		}
		e.start()
		id := e.run([2]string{"a", "A SLEEP=1"}, stepB)
		e.called(1)
		e.kill()
		time.Sleep(1500 * time.Millisecond)
		e.start()
		e.state(id, workflow.RunDone)
		e.want("start A", "start B")
		e.wantStepRuns(id, 2)
	})
}

func TestKillBetweenSteps(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		// What a daemon killed after one step finished and before the next
		// was created leaves behind.
		wf, taskID := e.workflow([2]string{"a", "A"}, stepB)
		run, err := e.s.CreateRun(e.ctx, wf.ID, taskID, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.ClaimRun(e.ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		steps, _ := e.s.ListSteps(e.ctx, wf.ID)
		sr, err := e.s.CreateStepRun(e.ctx, workflow.StepRun{RunID: run.ID, StepID: steps[0].ID, SessionExternalID: "s1"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.s.FinishStepRun(e.ctx, sr.ID, "done", "made it"); err != nil {
			t.Fatal(err)
		}
		e.start()
		e.state(run.ID, workflow.RunDone)
		e.want("start B")
		e.wantStepRuns(run.ID, 2)
	})
}

func TestNextStepWaitsForAProcessThatAlreadyHandedOff(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.start()
		id := e.run(slowA, stepB)
		e.called(1)
		// finish_step, mid-session.
		if err := e.s.FinishStepRun(e.ctx, e.stepRuns(id)[0].ID, "done", "early"); err != nil {
			t.Fatal(err)
		}
		e.kill()
		e.start()
		e.state(id, workflow.RunDone)
		e.want("start A", "start B")
		e.wantStepRuns(id, 2)
		var order []string
		for _, l := range e.lines() {
			order = append(order, strings.Fields(l)[0])
		}
		if want := "start end start end"; e.scoped && strings.Join(order, " ") != want {
			t.Errorf("order = %v, want B to start after A ended", order)
		}
	})
}

func TestKillAtGateAndAnswerTwice(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.start()
		id := e.run([2]string{"a", "A"}, [2]string{"gate", ""}, stepB)
		e.state(id, workflow.RunWaitingReview)
		e.kill()
		e.start()
		if err := e.runs.Decide(e.ctx, id, "approve", "first"); err != nil {
			t.Fatal(err)
		}
		e.state(id, workflow.RunDone)
		e.want("start A", "start B")
		e.wantStepRuns(id, 3)

		approvals, err := e.s.GetApproval(e.ctx, 1)
		if err != nil || approvals.Outcome != "approve" {
			t.Fatalf("approval = %+v, %v", approvals, err)
		}
		err = e.runs.Answer(e.ctx, "1", "reject", "second")
		var refused *wire.Error
		if !errors.As(err, &refused) || refused.Kind() != api.ErrAlreadyAnswered {
			t.Fatalf("second answer = %v, want already_answered", err)
		}
		if a := refused.Data.Answer; a == nil || a.OptionID != "approve" || a.Message != "first" {
			t.Errorf("the second client was told %+v, want the first answer", a)
		}
	})
}

func TestPauseResumeAndCancel(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.start()
		id := e.run([2]string{"a", "A SLEEP=30"}, stepB)
		e.called(1)
		if err := e.runs.Pause(e.ctx, id); err != nil {
			t.Fatal(err)
		}
		e.wait("the step to stop", func() bool {
			driving, err := e.runs.Driving(e.ctx, id)
			return err == nil && !driving
		})
		if left := (&runner.ProcExec{DBPath: e.db}).Leftovers(); len(left) != 0 {
			t.Errorf("still running after a pause: %+v", left)
		}
		if err := e.runs.Resume(e.ctx, id, false); err != nil {
			t.Fatal(err)
		}
		e.state(id, workflow.RunDone)
		e.want("start A", "resume The", "start B")

		if err := e.runs.Cancel(e.ctx, id); err == nil {
			t.Error("cancelled a run that had ended")
		}
	})
}

func TestPauseThenKillThenCancel(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.start()
		id := e.run([2]string{"a", "A SLEEP=30"})
		e.called(1)
		e.kill()
		// Paused by a write no daemon saw: the next one stops the step.
		if err := e.s.SetRunState(e.ctx, id, workflow.RunPaused); err != nil {
			t.Fatal(err)
		}
		e.start()
		e.wait("the leftover to be stopped", func() bool {
			return len((&runner.ProcExec{DBPath: e.db}).Leftovers()) == 0
		})
		if got := e.get(id).State; got != workflow.RunPaused {
			t.Errorf("state = %s, want paused", got)
		}
		if err := e.runs.Cancel(e.ctx, id); err != nil {
			t.Fatal(err)
		}
		e.state(id, workflow.RunCancelled)
		e.want("start A")
	})
}

func TestStopMidStepKeepsTheStep(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.start()
		id := e.run(slowA, stepB)
		e.called(1)
		e.stop()
		if got := e.get(id); got.State != workflow.RunRunning {
			t.Fatalf("state after a stop = %s %q, want running", got.State, got.Error)
		}
		e.start()
		e.state(id, workflow.RunDone)
		e.want(e.resumed([]string{"start A"}, []string{"start B"})...)
		e.wantStepRuns(id, 2)
	})
}

func TestRandomKillsRunNoStepTwice(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.start()
		id := e.run([2]string{"a", "A SLEEP=1"}, [2]string{"b", "B"}, [2]string{"c", "C SLEEP=1"}, [2]string{"d", "D"})
		for kills := 0; e.get(id).State != workflow.RunDone; kills++ {
			if st := e.get(id); st.State.Terminal() {
				t.Fatalf("run %s: %s", st.State, st.Error)
			}
			// Longer each time, so that it ends without systemd too.
			time.Sleep(time.Duration(rand.IntN(150+kills*60)) * time.Millisecond)
			e.kill()
			e.start()
		}
		e.wantStepRuns(id, 4)
		starts := map[string]int{}
		for _, inv := range e.invocations() {
			if mode, prompt, _ := strings.Cut(inv, " "); mode == "start" {
				starts[prompt]++
			} else if e.scoped {
				// A scope carries on, so a resume means a lost process.
				t.Errorf("a step was resumed: %v", e.invocations())
			}
		}
		for _, step := range []string{"A", "B", "C", "D"} {
			// Without a scope a process killed before it wrote anything
			// is started over, which is still one result per step.
			if n := starts[step]; n != 1 && (e.scoped || n == 0) {
				t.Errorf("step %s was started %d times: %v", step, n, e.invocations())
			}
		}
	})
}

func TestRetryAndRetryFresh(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		for _, fresh := range []bool{false, true} {
			_ = os.Remove(e.calls)
			wf, err := e.s.WorkflowByName(e.ctx, "wf")
			var taskID int64 = 1
			if err != nil {
				wf, taskID = e.workflow([2]string{"a", "FAIL"})
				e.start()
			}
			id, err := e.runs.Start(e.ctx, wf.ID, taskID, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			e.state(id, workflow.RunFailed)
			if fresh {
				// A fresh attempt is a first turn, so take the failure out.
				steps, _ := e.s.ListSteps(e.ctx, wf.ID)
				if err := e.s.SetStepPrompt(e.ctx, steps[0].ID, "FAIL"); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.runs.Retry(e.ctx, id, fresh); err != nil {
				t.Fatal(err)
			}
			if !fresh {
				e.state(id, workflow.RunDone)
				e.want("start FAIL", "resume The")
			} else {
				// The recorded prompt still says FAIL, so it fails again.
				e.called(2)
				e.state(id, workflow.RunFailed)
				e.want("start FAIL", "start FAIL")
			}
			e.wantStepRuns(id, 1)
		}
	})
}

func TestScheduleIsClaimedOnce(t *testing.T) {
	e := newEnv(t, false)
	wf, taskID := e.workflow([2]string{"a", "A"})
	sc, err := e.s.CreateSchedule(e.ctx, workflow.Schedule{
		Name: "s", WorkflowID: wf.ID, TaskID: taskID, Cwd: t.TempDir(), CronExpr: "* * * * *",
	}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	e.start()
	var started []int64
	for range 2 {
		id, skipped, err := e.runs.StartSchedule(e.ctx, sc.ID, true)
		if err != nil || skipped != "" {
			t.Fatal(skipped, err)
		}
		if id != 0 {
			started = append(started, id)
		}
	}
	if len(started) != 1 {
		t.Fatalf("runs for one due time = %v, want one", started)
	}
	e.state(started[0], workflow.RunDone)

	log, err := io.ReadAll(e.runs.FollowLog(e.ctx, started[0], e.stepRuns(started[0])[0].ID, 0))
	if err != nil || !strings.Contains(string(log), `"type":"result"`) {
		t.Errorf("run.log = %q, %v, want the whole log and then its end", log, err)
	}
}

func TestLeavesARunInTmuxAlone(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	e := newEnv(t, false)
	wf, taskID := e.workflow([2]string{"a", "A"})
	run, err := e.s.CreateRun(e.ctx, wf.ID, taskID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A runner from before the daemon: claimed, hosted in tmux.
	name := "tend-wf-1"
	if out, err := exec.Command("tmux", "-L", "tend", "new-session", "-d", "-s", name, "sleep 60").CombinedOutput(); err != nil {
		t.Skipf("tmux: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", "tend", "kill-server").Run() })
	_, _ = e.s.ClaimRun(e.ctx, run.ID)
	if err := e.s.SetRunTmuxSession(e.ctx, run.ID, name); err != nil {
		t.Fatal(err)
	}
	e.start()
	time.Sleep(1500 * time.Millisecond)
	e.wantStepRuns(run.ID, 0)
	if err := e.runs.Resume(e.ctx, run.ID, false); err == nil {
		t.Error("resumed a run whose tmux runner is alive")
	}
	// It dies without ending the run: that waits for resume, as before.
	_ = exec.Command("tmux", "-L", "tend", "kill-session", "-t", name).Run()
	time.Sleep(1500 * time.Millisecond)
	e.wantStepRuns(run.ID, 0)
	if err := e.runs.Resume(e.ctx, run.ID, false); err != nil {
		t.Fatal(err)
	}
	e.state(run.ID, workflow.RunDone)
}
