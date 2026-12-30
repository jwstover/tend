package holder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/unit"
)

var t0 = context.Background()

func testManager(db, socketDir string) (*Manager, error) {
	m, err := NewManager(db, slog.New(slog.DiscardHandler))
	if err != nil {
		return nil, err
	}
	m.socketDir = socketDir
	m.command = func(dir string) (*exec.Cmd, error) {
		return exec.Command(os.Args[0], roleHold, dir), nil
	}
	return m, nil
}

func agentRequest(id string, args ...string) Request {
	return Request{RequestID: id, Argv: append([]string{os.Args[0], roleAgent}, args...), Cwd: os.TempDir()}
}

// env is a database's holders, all removed when the test ends.
type env struct {
	t         *testing.T
	m         *Manager
	dir       string // beside the database
	socketDir string
}

// newEnv makes holders that are plain detached processes, unless the test
// has asked for systemd.
func newEnv(t *testing.T) *env {
	t.Helper()
	t.Setenv("TEND_NO_SYSTEMD", "1")
	return newEnvAsIs(t)
}

func newEnvAsIs(t *testing.T) *env {
	t.Helper()
	// Short, for the socket path's sake.
	socketDir, err := os.MkdirTemp("", "th")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	e := &env{t: t, dir: t.TempDir(), socketDir: socketDir}
	if e.m, err = testManager(inDir(e.dir, "tend.db"), socketDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		holders, err := e.m.Find()
		if err != nil {
			t.Error(err)
		}
		for _, h := range holders {
			if err := h.Remove(t0); err != nil {
				t.Error(err)
			}
		}
	})
	return e
}

func (e *env) start(req Request) *Holder {
	e.t.Helper()
	h, err := e.m.Start(t0, req)
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

func attach(t *testing.T, h *Holder, from int64) *Conn {
	t.Helper()
	c, err := h.Attach(from)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func next(t *testing.T, c *Conn) Record {
	t.Helper()
	type got struct {
		r   Record
		err error
	}
	ch := make(chan got, 1)
	go func() {
		r, err := c.Next()
		ch <- got{r, err}
	}()
	select {
	case g := <-ch:
		if g.err != nil {
			t.Fatal(g.err)
		}
		return g.r
	case <-time.After(20 * time.Second):
		t.Fatal("no record")
		return Record{}
	}
}

// drain reads to the end and returns every record.
func drain(t *testing.T, c *Conn) []Record {
	t.Helper()
	var out []Record
	for {
		r := next(t, c)
		out = append(out, r)
		if r.Kind == Ended {
			if _, err := c.Next(); !errors.Is(err, io.EOF) {
				t.Fatalf("after the end: %v", err)
			}
			return out
		}
	}
}

func endOf(t *testing.T, recs []Record) End {
	t.Helper()
	last := recs[len(recs)-1]
	if last.End == nil {
		t.Fatalf("no end, got %q", last.Raw)
	}
	return *last.End
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("waiting for " + what)
		}
	}
}

// childPID reads the pid a spawning agent reports.
func childPID(t *testing.T, c *Conn) int {
	t.Helper()
	pid, err := strconv.Atoi(string(next(t, c).Data))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func readPids(t *testing.T, h *Holder) pids {
	t.Helper()
	var p pids
	if err := readJSON(inDir(h.dir, pidFile), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// gone fails unless each process has ended.
func gone(t *testing.T, pids ...int) {
	t.Helper()
	for _, pid := range pids {
		waitUntil(t, fmt.Sprintf("process %d to end", pid), func() bool { return startOf(pid) == "" })
	}
}

// checkExactlyOnce checks that the agent got every message once and in
// order, and that what daemons applied is the log, updates in order.
func checkExactlyOnce(t *testing.T, h *Holder, got, journal string, turns int) {
	t.Helper()
	b, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	seen, prompts, answers := map[string]bool{}, 0, 0
	for l := range strings.Lines(string(b)) {
		var m rpcMsg
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("the agent got a broken line: %.80q", l)
		}
		k := m.Method + string(m.ID)
		if seen[k] {
			t.Fatalf("the agent got %s twice", k)
		}
		seen[k] = true
		switch m.Method {
		case "session/prompt":
			if want := fmt.Sprintf(`"prompt-%d"`, prompts); string(m.ID) != want {
				t.Fatalf("prompt %s, want %s", m.ID, want)
			}
			prompts++
		case "":
			answers++
		}
	}
	if prompts != turns || answers != turns {
		t.Fatalf("%d prompts and %d answers, want %d", prompts, answers, turns)
	}

	applied, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(inDir(h.dir, logFile))
	if err != nil {
		t.Fatal(err)
	}
	var records strings.Builder
	updates := 0
	for l := range strings.Lines(string(applied)) {
		var e journalEntry
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatal(err)
		}
		records.WriteString(e.Rec + "\n")
		if int64(records.Len()) != e.Next {
			t.Fatalf("a record at offset %d says %d", records.Len(), e.Next)
		}
		var m struct {
			Method string
			Params struct{ Seq *int }
		}
		if strings.HasPrefix(e.Rec, "< ") && json.Unmarshal([]byte(e.Rec[2:]), &m) == nil && m.Method == "session/update" {
			if *m.Params.Seq != updates {
				t.Fatalf("applied update %d, want %d", *m.Params.Seq, updates)
			}
			updates++
		}
	}
	if !strings.HasPrefix(string(log), records.String()) {
		t.Fatal("what was applied is not a prefix of the log")
	}
	if updates != turns*updatesPerTurn {
		t.Fatalf("%d updates applied, want %d", updates, turns*updatesPerTurn)
	}
}

// The spike's test: daemons are SIGKILLed at random, some after half a
// line, until the script is done. TEND_HOLDER_FUZZ_ROUNDS runs more of it.
func TestRandomKills(t *testing.T) {
	rounds, turns := 3, 12
	if n, err := strconv.Atoi(os.Getenv("TEND_HOLDER_FUZZ_ROUNDS")); err == nil {
		rounds, turns = n, 40
	}
	e := newEnv(t)
	for round := range rounds {
		work := t.TempDir()
		got, journal, loaded := inDir(work, "got"), inDir(work, "journal"), inDir(work, "loaded")
		h := e.start(agentRequest(fmt.Sprintf("round-%d", round), "script", got))
		kills, halves := 0, 0
		for {
			d := exec.Command(os.Args[0], roleDaemon, h.dir, journal, loaded, strconv.Itoa(turns))
			d.Stderr = os.Stderr
			// A race build otherwise sleeps a second on its way out, and a
			// daemon that has finished is killed before it has left.
			d.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0")
			if err := d.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- d.Wait() }()
			var result error
			finished := false
			// The clock starts when the daemon has read its journal.
			for !exists(loaded) && !finished {
				select {
				case result = <-done:
					finished = true
				case <-time.After(time.Millisecond):
				}
			}
			_ = os.Remove(loaded)
			// A daemon given ever longer gets through however slow the
			// machine is.
			life := rand.N(40*time.Millisecond + time.Duration(kills)*time.Millisecond)
			if !finished {
				select {
				case result = <-done:
					finished = true
				case <-time.After(life):
				}
			}
			if finished {
				if result != nil {
					t.Fatal("daemon:", result)
				}
				break
			}
			_ = d.Process.Kill()
			<-done //nolint:errcheck // only waits for it to end
			kills++
			if rand.IntN(3) == 0 { // a daemon that died halfway through writing a line
				c, err := net.Dial("unix", h.spec.Socket)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = fmt.Fprintf(c, "{\"protocol\":1,\"from\":0}\nhalf-%d {\"id\":\"ha", kills)
				_ = c.Close()
				halves++
			}
		}
		checkExactlyOnce(t, h, got, journal, turns)
		if said, _ := os.ReadFile(inDir(h.dir, outputFile)); len(said) > 0 {
			t.Fatalf("the holder complained: %s", said)
		}
		t.Logf("round %d: %d daemons killed, %d half lines", round, kills, halves)
		if err := h.Remove(t0); err != nil {
			t.Fatal(err)
		}
	}
}

// stopsUnderDaemon starts a holder from a daemon of its own, stops that
// daemon with stop, and continues the conversation from a new one.
func stopsUnderDaemon(t *testing.T, e *env, wrap func(*exec.Cmd) *exec.Cmd, stop func(*exec.Cmd)) {
	t.Helper()
	work := t.TempDir()
	starter := exec.Command(os.Args[0], roleStarter, e.m.dbPath, e.socketDir, work)
	starter.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	starter.Stderr = os.Stderr
	starter = wrap(starter)
	if err := starter.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = starter.Wait(); close(exited) }()
	t.Cleanup(func() { _ = starter.Process.Kill(); <-exited })
	waitUntil(t, "the permission request", func() bool { return exists(inDir(work, "waiting")) })

	holders, err := e.m.Find()
	if err != nil || len(holders) != 1 {
		t.Fatal(holders, err)
	}
	before := readPids(t, holders[0])
	stop(starter)
	select {
	case <-exited:
	case <-time.After(20 * time.Second):
		t.Fatal("the daemon did not stop")
	}

	// A restarted daemon.
	m, err := testManager(e.m.dbPath, e.socketDir)
	if err != nil {
		t.Fatal(err)
	}
	holders, err = m.Recover(t0)
	if err != nil || len(holders) != 1 {
		t.Fatal(holders, err)
	}
	h := holders[0]
	if !h.Alive() || !is(before.PID, before.Start) || !is(before.AgentPID, before.AgentStart) {
		t.Fatal("the holder or its agent went with the daemon")
	}
	if h.RequestID() != "starter" {
		t.Fatal(h.RequestID())
	}
	d := &testDaemon{h: h, journal: inDir(work, "journal"), perm: "allow", prompts: 3}
	if err := d.drive(nil, nil); err != nil {
		t.Fatal(err)
	}
	checkExactlyOnce(t, h, inDir(work, "got"), inDir(work, "journal"), 3)
}

func TestHolderOutlivesDaemonProcessGroup(t *testing.T) {
	e := newEnv(t)
	stopsUnderDaemon(t, e, func(c *exec.Cmd) *exec.Cmd { return c }, func(c *exec.Cmd) {
		if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	})
}

func TestHolderOutlivesDaemonUnit(t *testing.T) {
	if os.Getenv("TEND_NO_SYSTEMD") != "" || !unit.Available() {
		t.Skip("no systemd user manager")
	}
	e := newEnvAsIs(t)
	name := unit.Name("test-daemon")
	t.Cleanup(func() { _ = unit.Stop(t0, name) })
	stopsUnderDaemon(t, e, func(c *exec.Cmd) *exec.Cmd {
		w, err := unit.Wrap(c, name)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}, func(*exec.Cmd) {
		if err := unit.Stop(t0, name); err != nil {
			t.Fatal(err)
		}
	})
}

// Under systemd a holder is a unit named after its request, and removing
// it leaves neither the unit nor anything the agent started.
func TestHolderUnit(t *testing.T) {
	if os.Getenv("TEND_NO_SYSTEMD") != "" || !unit.Available() {
		t.Skip("no systemd user manager")
	}
	for _, how := range []string{"remove", "kill the holder"} {
		t.Run(how, func(t *testing.T) {
			e := newEnvAsIs(t)
			h := e.start(agentRequest("unit-"+how, "spawn"))
			t.Cleanup(func() { _ = unit.Stop(t0, h.spec.Unit) })
			if !strings.Contains(h.spec.Unit, name("", "unit-"+how)) || !unit.Active(h.spec.Unit) {
				t.Fatalf("unit %q", h.spec.Unit)
			}
			c := attach(t, h, 0)
			child := childPID(t, c)
			p := readPids(t, h)
			if how == "kill the holder" {
				_ = syscall.Kill(p.PID, syscall.SIGKILL)
				if end := endOf(t, drain(t, c)); end.Reason != ReasonHolderDied {
					t.Fatal(end)
				}
				if _, err := e.m.Recover(t0); err != nil {
					t.Fatal(err)
				}
			} else if err := h.Remove(t0); err != nil {
				t.Fatal(err)
			}
			gone(t, p.PID, p.AgentPID, child)
			waitUntil(t, "the unit to go", func() bool { return !unit.Active(h.spec.Unit) })
		})
	}
}

func TestRestartedDaemonFindsEveryHolder(t *testing.T) {
	e := newEnv(t)
	saved := map[string]int64{}
	for i := range 3 {
		id := fmt.Sprintf("req-%d", i)
		h := e.start(agentRequest(id, "echo"))
		c := attach(t, h, 0)
		if err := c.Send("a", []byte(id+" first")); err != nil {
			t.Fatal(err)
		}
		next(t, c) // our line
		saved[id] = next(t, c).Next
		if err := c.Send("b", []byte(id+" second")); err != nil {
			t.Fatal(err)
		}
		_ = c.Close() // the daemon goes without applying the rest
	}
	m, err := testManager(e.m.dbPath, e.socketDir)
	if err != nil {
		t.Fatal(err)
	}
	holders, err := m.Recover(t0)
	if err != nil || len(holders) != 3 {
		t.Fatal(len(holders), err)
	}
	for _, h := range holders {
		c := attach(t, h, saved[h.RequestID()])
		// Sent again, as a daemon does that cannot know it was taken.
		if err := c.Send("b", []byte(h.RequestID()+" second")); err != nil {
			t.Fatal(err)
		}
		if err := c.Send("c", []byte("third")); err != nil {
			t.Fatal(err)
		}
		// The agent's replies interleave with our lines in either order.
		var sent, echoed []string
		for len(sent) < 2 || len(echoed) < 2 {
			switch r := next(t, c); r.Kind {
			case ToAgent:
				sent = append(sent, r.Key)
			case FromAgent:
				echoed = append(echoed, string(r.Data))
			default:
				t.Fatalf("%q", r.Raw)
			}
		}
		want := fmt.Sprintf("[b c] [echo %s second echo third]", h.RequestID())
		if got := fmt.Sprint(sent, " ", echoed); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
}

func TestNewestConnectionWins(t *testing.T) {
	e := newEnv(t)
	h := e.start(agentRequest("r", "echo"))
	old := attach(t, h, 0)
	if err := old.Send("a", []byte("one")); err != nil {
		t.Fatal(err)
	}
	next(t, old)
	next(t, old)
	cur := attach(t, h, 0)
	if _, err := old.Next(); !errors.Is(err, ErrDisconnected) {
		t.Fatal(err)
	}
	next(t, cur)
	if r := next(t, cur); string(r.Data) != "echo one" {
		t.Fatalf("%q", r.Raw)
	}
}

// An agent that leaves ends the session, though something it started is
// still holding its output; that goes too.
func TestAgentExit(t *testing.T) {
	e := newEnv(t)
	h := e.start(agentRequest("r", "spawn-exit"))
	c := attach(t, h, 0)
	child := childPID(t, c)
	recs := drain(t, c)
	if end := endOf(t, recs); end.Reason != ReasonExited || end.ExitCode != 3 || len(recs) != 1 {
		t.Fatalf("%+v after %d records", end, len(recs))
	}
	gone(t, child)
	waitUntil(t, "the holder to end", func() bool { return !h.Alive() })
	if said, _ := os.ReadFile(h.Stderr()); !strings.Contains(string(said), "giving up") {
		t.Fatalf("stderr %q", said)
	}
}

func TestStop(t *testing.T) {
	e := newEnv(t)
	h := e.start(agentRequest("r", "spawn"))
	c := attach(t, h, 0)
	child := childPID(t, c)
	p := readPids(t, h)
	if err := h.Stop(t0); err != nil {
		t.Fatal(err)
	}
	if end := endOf(t, drain(t, c)); end.Reason != ReasonStopped {
		t.Fatal(end)
	}
	gone(t, p.PID, p.AgentPID, child)
	// The log is there to be read, from the file now.
	later := attach(t, h, 0)
	if end := endOf(t, drain(t, later)); end.Reason != ReasonStopped {
		t.Fatal(end)
	}
	if err := later.Send("k", []byte("x")); !errors.Is(err, ErrEnded) {
		t.Fatal(err)
	}
}

func TestKilledHolder(t *testing.T) {
	e := newEnv(t)
	h := e.start(agentRequest("r", "spawn"))
	c := attach(t, h, 0)
	child := childPID(t, c)
	// Without a unit nothing ties the command to a holder that is gone.
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	p := readPids(t, h)
	if err := syscall.Kill(p.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if end := endOf(t, drain(t, c)); end.Reason != ReasonHolderDied {
		t.Fatal(end)
	}
	if _, err := e.m.Recover(t0); err != nil {
		t.Fatal(err)
	}
	gone(t, p.PID, p.AgentPID)
}

func TestLargeLog(t *testing.T) {
	e := newEnv(t)
	const lines = 48
	h := e.start(agentRequest("r", "big", strconv.Itoa(lines)))
	c := attach(t, h, 0)
	var at []int64
	for i := range lines {
		r := next(t, c)
		if !strings.HasPrefix(string(r.Data), strconv.Itoa(i)+" x") || len(r.Data) < 1<<20 {
			t.Fatalf("line %d: %.20q, %d bytes", i, r.Data, len(r.Data))
		}
		at = append(at, r.Next)
	}
	later := attach(t, h, at[lines-2])
	if r := next(t, later); r.Next != at[lines-1] || !strings.HasPrefix(string(r.Data), strconv.Itoa(lines-1)+" ") {
		t.Fatalf("resumed at %.20q", r.Data)
	}
}

func TestStderrIsBounded(t *testing.T) {
	e := newEnv(t)
	h := e.start(agentRequest("r", "noisy"))
	drain(t, attach(t, h, 0))
	b, err := os.ReadFile(h.Stderr())
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxStderr || !strings.Contains(string(b), "004095 ") {
		t.Fatalf("%d bytes of stderr", len(b))
	}
}

func TestDiskFull(t *testing.T) {
	for _, tc := range []struct {
		name string
		dead bool // giving up the reserve makes no room
	}{{name: "the reserve makes room"}, {name: "no room at all", dead: true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			t.Setenv(envLogLimit, "20000")
			if tc.dead {
				t.Setenv(envLogDead, "1")
			}
			h := e.start(agentRequest("r", "spawn-flood"))
			c := attach(t, h, 0)
			child := childPID(t, c)
			p := readPids(t, h)
			recs := drain(t, c)
			end := endOf(t, recs)
			if end.Reason != ReasonDiskFull || !strings.Contains(end.Detail, "no space") {
				t.Fatalf("%+v", end)
			}
			gone(t, p.PID, p.AgentPID, child)

			// Only whole records are in the file.
			log, err := os.ReadFile(inDir(h.dir, logFile))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(string(log), "\n") {
				t.Fatal("half a record was left")
			}
			for l := range strings.Lines(string(log)) {
				if strings.HasPrefix(l, "< x") && len(l) != 1003 {
					t.Fatalf("a cut record of %d bytes", len(l))
				}
			}
			// A daemon that comes later learns why if it could be written.
			want := ReasonDiskFull
			if tc.dead {
				want = ReasonHolderDied
			}
			if end := endOf(t, drain(t, attach(t, h, 0))); end.Reason != want {
				t.Fatalf("later: %+v", end)
			}
		})
	}
}

// A real full disk: a tiny tmpfs in a namespace of its own.
func TestDiskFullTmpfs(t *testing.T) {
	const inside = "TEND_HOLDER_TMPFS"
	if mnt := os.Getenv(inside); mnt != "" {
		fillTmpfs(t, mnt)
		return
	}
	mnt := t.TempDir()
	script := `mount -t tmpfs -o size=2m tmpfs "$0" || exit 77; exec "$@"`
	if exec.Command("unshare", "-rm", "sh", "-c", `mount -t tmpfs tmpfs "$0"`, mnt).Run() != nil {
		t.Skip("cannot mount a tmpfs without privileges here")
	}
	c := exec.Command("unshare", "-rm", "sh", "-c", script, mnt, os.Args[0], "-test.run=^TestDiskFullTmpfs$", "-test.v")
	c.Env = append(os.Environ(), inside+"="+mnt, "TEND_NO_SYSTEMD=1")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func fillTmpfs(t *testing.T, mnt string) {
	socketDir, err := os.MkdirTemp("", "th")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDir)
	m, err := testManager(inDir(mnt, "tend.db"), socketDir)
	if err != nil {
		t.Fatal(err)
	}
	h, err := m.Start(t0, agentRequest("r", "spawn-flood"))
	if err != nil {
		t.Fatal(err)
	}
	c := attach(t, h, 0)
	child := childPID(t, c)
	p := readPids(t, h)
	if end := endOf(t, drain(t, c)); end.Reason != ReasonDiskFull {
		t.Fatalf("%+v", end)
	}
	gone(t, p.PID, p.AgentPID, child)
	waitUntil(t, "the holder to end", func() bool { return !h.Alive() })
	if end := endOf(t, drain(t, attach(t, h, 0))); end.Reason != ReasonDiskFull {
		t.Fatalf("later: %+v", end)
	}
	if err := h.Remove(t0); err != nil {
		t.Fatal(err)
	}
}

func TestLookup(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.m.root, name("", "r"))
	lookup := func(want Outcome) {
		t.Helper()
		if _, got := e.m.Lookup("", "r"); got != want {
			t.Fatalf("outcome %d, want %d", got, want)
		}
	}
	lookup(NotCreated)

	// A daemon that died between making the directory and the holder
	// coming up. Having said "not created", nothing may start there.
	for _, leftover := range []func(){
		func() {},
		func() {
			if err := writeJSON(inDir(dir, specFile), spec{Protocol: 1, RequestID: "r",
				Argv: []string{"true"}, Socket: filepath.Join(e.socketDir, "s")}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		leftover()
		lookup(NotCreated)
		if exists(dir) {
			t.Fatal("the directory is still there")
		}
		if err := Run(dir); err == nil {
			t.Fatal("a late holder ran")
		}
	}

	h := e.start(agentRequest("r", "echo"))
	lookup(Created)
	if again := e.start(agentRequest("r", "echo")); again.dir != h.dir || readPids(t, again) != readPids(t, h) {
		t.Fatal("a second holder was started")
	}
	// Another device's request of the same name is another holder.
	if _, got := e.m.Lookup("phone", "r"); got != NotCreated {
		t.Fatal(got)
	}
	// A directory runs once.
	if err := h.Stop(t0); err != nil {
		t.Fatal(err)
	}
	if err := Run(h.dir); err == nil {
		t.Fatal("ran twice")
	}
	lookup(Created)
}

func TestLookupWhileStarting(t *testing.T) {
	dir := t.TempDir()
	lock, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if got := settle(dir, 50*time.Millisecond); got != Unknown {
		t.Fatal(got)
	}
	if !exists(dir) {
		t.Fatal("removed a directory in use")
	}
}

func TestStartFailures(t *testing.T) {
	e := newEnv(t)
	if _, err := e.m.Start(t0, Request{RequestID: "a", Argv: []string{"tend-no-such-agent"}}); err == nil {
		t.Fatal("started nothing")
	}
	// Found, but it cannot be run: the holder says so.
	req := agentRequest("b", "quiet")
	req.Cwd = filepath.Join(t.TempDir(), "missing")
	h := e.start(req)
	if end := endOf(t, drain(t, attach(t, h, 0))); end.Reason != ReasonStartFailed || end.Detail == "" {
		t.Fatalf("%+v", end)
	}
	// A holder that never comes up leaves nothing.
	e.m.command = func(string) (*exec.Cmd, error) { return exec.Command("false"), nil }
	if _, err := e.m.Start(t0, agentRequest("c", "quiet")); err == nil {
		t.Fatal("no error")
	}
	if exists(filepath.Join(e.m.root, name("", "c"))) {
		t.Fatal("its directory is still there")
	}
}

// The log has the conversation and the account: nobody else may read it,
// whatever the umask, and Remove leaves nothing.
func TestPrivateAndRemoved(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	e := newEnv(t)
	h := e.start(agentRequest("r", "echo"))
	c := attach(t, h, 0)
	if err := c.Send("a", []byte("secret")); err != nil {
		t.Fatal(err)
	}
	next(t, c)
	next(t, c)

	private := func(path string) {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is %v", path, info.Mode())
		}
	}
	private(h.spec.Socket)
	private(e.socketDir)
	seen := 0
	if err := filepath.WalkDir(e.m.root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		private(path)
		seen++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if seen < 7 {
		t.Fatalf("only %d files", seen)
	}

	if err := h.Remove(t0); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{e.m.root, e.socketDir} {
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Errorf("left in %s: %v %v", dir, left, err)
		}
	}
}

func TestSocketComesBack(t *testing.T) {
	e := newEnv(t)
	h := e.start(agentRequest("r", "echo"))
	if err := os.Remove(h.spec.Socket); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the socket", func() bool { return exists(h.spec.Socket) })
	c := attach(t, h, 0)
	if err := c.Send("a", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	next(t, c)
	if r := next(t, c); string(r.Data) != "echo hi" {
		t.Fatalf("%q", r.Raw)
	}
}
