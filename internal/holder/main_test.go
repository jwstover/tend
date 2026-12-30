package holder

// The tests run holders, agents and daemons as real processes: this test
// binary, started again with a role for its first argument.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	roleHold    = "hold-test"
	roleAgent   = "agent-test"
	roleDaemon  = "daemon-test"
	roleStarter = "starter-test"
	// envLogLimit fills the holder's disk after that many bytes of log;
	// envLogDead keeps it full.
	envLogLimit = "TEND_HOLDER_LOG_LIMIT"
	envLogDead  = "TEND_HOLDER_LOG_DEAD"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		var err error
		switch args := os.Args[2:]; os.Args[1] {
		case roleHold:
			err = runTestHolder(args[0])
		case roleAgent:
			err = runAgent(args)
		case roleDaemon:
			err = runDaemon(args[0], args[1], args[2], args[3:])
		case roleStarter:
			err = runStarter(args[0], args[1], args[2])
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

// fullDisk fails like a disk with limit bytes left: a write that does not
// fit is cut short. Giving up the reserve makes room again, unless dead.
type fullDisk struct {
	w       io.Writer
	left    int
	reserve string
	dead    bool
}

func (d *fullDisk) Write(b []byte) (int, error) {
	if len(b) <= d.left || (!d.dead && !exists(d.reserve)) {
		d.left -= len(b)
		return d.w.Write(b)
	}
	n, _ := d.w.Write(b[:max(0, d.left)])
	d.left = 0
	return n, syscall.ENOSPC
}

func runTestHolder(dir string) error {
	limit := os.Getenv(envLogLimit)
	if limit == "" {
		return Run(dir)
	}
	n, err := strconv.Atoi(limit)
	if err != nil {
		return err
	}
	return run(dir, func(w io.Writer) io.Writer {
		return &fullDisk{w: w, left: n, reserve: inDir(dir, reserveFile), dead: os.Getenv(envLogDead) != ""}
	})
}

type rpcMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// updatesPerTurn is what the fake agent writes for one prompt and its
// permission answer.
const updatesPerTurn = 80

// runAgent is a stand-in agent. Its first argument says what kind.
func runAgent(args []string) error {
	switch args[0] {
	case "script":
		return scriptAgent(args[1])
	case "spawn", "spawn-exit", "spawn-flood":
		// A command in a session of its own, as Claude runs them,
		// holding the agent's stdout.
		c := exec.Command("sleep", "300")
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := c.Start(); err != nil {
			return err
		}
		fmt.Printf("%d\n", c.Process.Pid)
		switch args[0] {
		case "spawn-exit":
			fmt.Fprintln(os.Stderr, "giving up")
			fmt.Print("half a li")
			os.Exit(3)
		case "spawn-flood":
			return flood()
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		return nil
	case "echo":
		r := bufio.NewReader(os.Stdin)
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				return nil
			}
			fmt.Print("echo " + l)
		}
	case "big": // lines of 1 MiB, then waits
		n, _ := strconv.Atoi(args[1])
		for i := range n {
			fmt.Printf("%d %s\n", i, strings.Repeat("x", 1<<20))
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		return nil
	case "noisy": // a great deal of stderr
		for i := range 4096 {
			fmt.Fprintf(os.Stderr, "%06d %s\n", i, strings.Repeat("e", 1024))
		}
		return nil
	case "quiet":
		return nil
	}
	return fmt.Errorf("unknown agent %q", args[0])
}

func flood() error {
	line := strings.Repeat("x", 1000)
	for {
		if _, err := fmt.Println(line); err != nil {
			return nil
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// scriptAgent records every line it receives and answers each prompt with
// numbered updates, some large, and one permission request.
func scriptAgent(path string) error {
	got, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(os.Stdout, 700) // small, so lines arrive in pieces
	seq := 0
	say := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = w.Write(append(b, '\n'))
		_ = w.Flush()
	}
	r := bufio.NewReaderSize(os.Stdin, 1<<16)
	var turn json.RawMessage
	updates := func() {
		for range updatesPerTurn / 2 {
			size := 40
			if seq%200 == 199 {
				size = 1 << 20
			}
			say(map[string]any{"method": "session/update", "params": map[string]any{"seq": seq, "pad": strings.Repeat("x", size)}})
			seq++
			if seq%7 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
	}
	for {
		l, err := r.ReadBytes('\n')
		if err != nil {
			return nil // like the real adapter: stdin closed, so leave
		}
		_, _ = got.Write(l)
		var m rpcMsg
		if err := json.Unmarshal(l, &m); err != nil {
			fmt.Fprintln(got, "BROKEN")
			continue
		}
		switch m.Method {
		case "session/prompt":
			turn = m.ID
			updates()
			say(map[string]any{"id": seq, "method": "session/request_permission", "params": map[string]any{}})
		case "": // the permission answer
			updates()
			say(map[string]any{"id": turn, "result": map[string]any{}})
		default:
			say(map[string]any{"id": m.ID, "result": map[string]any{}})
		}
	}
}

// journalEntry is one record a daemon has applied, and the offset past it.
// Writing it is one write; in tend it will be one SQLite transaction.
type journalEntry struct {
	Next int64  `json:"next"`
	Rec  string `json:"rec"`
}

// testDaemon drives a scripted session through a holder and can be killed
// at any instruction. All it knows is in its journal.
type testDaemon struct {
	h       *Holder
	journal string
	perm    string // "allow", or "wait" to leave requests unanswered
	prompts int

	next    int64
	taken   map[string]bool
	replies map[string]bool
	pending map[string]bool // the agent's permission requests
	ended   *End
}

func (d *testDaemon) apply(rec Record) {
	switch rec.Kind {
	case Ended:
		d.ended = rec.End
	case ToAgent:
		d.taken[rec.Key] = true
		var m rpcMsg
		if json.Unmarshal(rec.Data, &m) == nil && m.Method == "" {
			delete(d.pending, string(m.ID))
		}
	case FromAgent:
		var m rpcMsg
		if json.Unmarshal(rec.Data, &m) != nil {
			return
		}
		switch {
		case m.Method != "" && m.ID != nil:
			d.pending[string(m.ID)] = true
		case m.ID != nil:
			var id string
			_ = json.Unmarshal(m.ID, &id)
			d.replies[id] = true
		}
	}
}

// load reads the journal back, dropping a torn last write.
func (d *testDaemon) load() (*os.File, error) {
	d.taken, d.replies, d.pending, d.next = map[string]bool{}, map[string]bool{}, map[string]bool{}, 0
	b, err := os.ReadFile(d.journal)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	whole := strings.LastIndexByte(string(b), '\n') + 1
	for l := range strings.Lines(string(b[:whole])) {
		var e journalEntry
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			return nil, fmt.Errorf("journal: %w", err)
		}
		d.apply(ParseRecord([]byte(e.Rec)))
		d.next = e.Next
	}
	if err := os.WriteFile(d.journal, b[:whole], 0o600); err != nil {
		return nil, err
	}
	return os.OpenFile(d.journal, os.O_WRONLY|os.O_APPEND, 0o600)
}

// wanted is all that should have been sent by now. Sending is idempotent,
// so after a crash the daemon simply works it out again.
func (d *testDaemon) wanted() (out [][2]string, finished bool) {
	for id := range d.pending {
		if d.perm == "allow" {
			out = append(out, [2]string{"answer-" + id, fmt.Sprintf(`{"id":%s,"result":{}}`, id)})
		}
	}
	for i := -1; i < d.prompts; i++ {
		id, method := fmt.Sprintf("prompt-%d", i), "session/prompt"
		if i < 0 {
			id, method = "new", "session/new"
		}
		if !d.replies[id] {
			return append(out, [2]string{id, fmt.Sprintf(`{"id":%q,"method":%q}`, id, method)}), false
		}
	}
	return out, true
}

// drive runs until the script is done, the session ends, or stop says so.
// loaded is called once the journal has been read.
func (d *testDaemon) drive(loaded func(), stop func() bool) error {
	journal, err := d.load()
	if err != nil {
		return err
	}
	defer journal.Close()
	if loaded != nil {
		loaded()
	}
	for {
		err := d.session(journal, stop)
		if !errors.Is(err, ErrDisconnected) {
			return err
		}
		time.Sleep(20 * time.Millisecond) // a closed connection is not a dead holder
	}
}

func (d *testDaemon) session(journal *os.File, stop func() bool) error {
	c, err := d.h.Attach(d.next)
	if err != nil {
		return err
	}
	defer c.Close()
	for {
		out, finished := d.wanted()
		if finished || d.ended != nil || (stop != nil && stop()) {
			return nil
		}
		for _, m := range out {
			if !d.taken[m[0]] {
				if err := c.Send(m[0], []byte(m[1])); err != nil && !errors.Is(err, ErrEnded) {
					return err
				}
			}
		}
		rec, err := c.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		e, _ := json.Marshal(journalEntry{Next: rec.Next, Rec: string(rec.Raw)})
		if _, err := journal.Write(append(e, '\n')); err != nil {
			return err
		}
		d.next = rec.Next
		d.apply(rec)
	}
}

// runDaemon is a daemon process for the fuzz test. It touches loaded once
// it has read its journal, which is where its killer's clock starts.
func runDaemon(holderDir, journal, loaded string, args []string) error {
	h, err := load(holderDir)
	if err != nil {
		return err
	}
	turns, err := strconv.Atoi(args[0])
	if err != nil {
		return err
	}
	d := &testDaemon{h: h, journal: journal, perm: "allow", prompts: turns}
	return d.drive(func() { _ = os.WriteFile(loaded, nil, 0o600) }, nil)
}

// runStarter is a daemon that starts a holder, leaves a permission request
// unanswered and stays until it is stopped from outside.
func runStarter(db, socketDir, work string) error {
	m, err := testManager(db, socketDir)
	if err != nil {
		return err
	}
	h, err := m.Start(t0, agentRequest("starter", "script", inDir(work, "got")))
	if err != nil {
		return err
	}
	d := &testDaemon{h: h, journal: inDir(work, "journal"), perm: "wait", prompts: 3}
	if err := d.drive(nil, func() bool { return len(d.pending) > 0 }); err != nil {
		return err
	}
	if err := os.WriteFile(inDir(work, "waiting"), nil, 0o600); err != nil {
		return err
	}
	select {}
}
