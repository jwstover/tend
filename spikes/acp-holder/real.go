package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// session is one real Claude session under test: a holder, the adapter in it,
// and whichever daemon is alive now.
type session struct {
	name     string
	agent    []string
	dir, cwd string
	args     []string
	d        *exec.Cmd
	t0       time.Time
}

// viaJob, when set, is how a launchd job started for the daemon starts its
// holder; the daemon is then stopped with bootout, not SIGKILL.
var (
	viaJob  string
	jobTag  string            // keeps the labels of runs at the same time apart
	jobVars map[string]string // the job's EnvironmentVariables
)

func (s *session) jobID() string { return "real-" + jobTag + s.name }

func (s *session) say(format string, a ...any) {
	fmt.Printf("  %6.2fs  %s\n", time.Since(s.t0).Seconds(), fmt.Sprintf(format, a...))
}

func newSession(root, name, cwd string, args ...string) (*session, error) {
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	adapter, err := filepath.Abs("node_modules/.bin/claude-agent-acp")
	if err != nil {
		return nil, err
	}
	node, err := exec.LookPath("node") // launchd's PATH would not find it
	if err != nil {
		return nil, err
	}
	s := &session{name: name, agent: []string{node, adapter}, dir: dir, cwd: cwd, args: append([]string{"daemon", "-dir", dir, "-cwd", cwd}, args...), t0: time.Now()}
	if viaJob != "" {
		return s, nil // the job starts it
	}
	if err := startHolder(dir, s.agent); err != nil {
		return nil, err
	}
	return s, waitFor(filepath.Join(dir, sockName))
}

func (s *session) start() {
	self, _ := os.Executable()
	if viaJob != "" {
		args := append([]string{self, "job", "-id", s.jobID(), "-method", viaJob, "-agent", strings.Join(s.agent, "|")}, s.args[1:]...)
		p := plist{label: labelPrefix + s.jobID(), args: args, env: jobVars, stderr: filepath.Join(s.dir, "daemon.stderr")}
		path := filepath.Join(s.dir, "daemon.plist")
		if err := errors.Join(p.write(path), bootstrap(path), waitFor(filepath.Join(s.dir, sockName))); err != nil {
			panic(err)
		}
		return
	}
	s.d = exec.Command(self, s.args...)
	s.d.Stderr = os.Stderr
	if err := s.d.Start(); err != nil {
		panic(err)
	}
}

func (s *session) kill9() {
	if viaJob != "" {
		d := readPid(filepath.Join(s.dir, "daemon.pid"))
		err := bootout(labelPrefix + s.jobID())
		s.say("daemon's job booted out (%v), daemon alive: %v", err, alive(d))
		return
	}
	_ = s.d.Process.Kill()
	_ = s.d.Wait()
	s.say("daemon SIGKILLed")
}

func (s *session) log() string {
	b, _ := os.ReadFile(filepath.Join(s.dir, logName))
	return string(b)
}

// until polls the holder's log, which grows with or without a daemon.
func (s *session) until(what string, limit time.Duration, ok func(string) bool) error {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok(s.log()) {
			s.say("%s", what)
			return nil
		}
	}
	return fmt.Errorf("timed out waiting for: %s", what)
}

func (s *session) finish() error {
	if viaJob != "" {
		err := poll("the daemon to finish", 90*time.Second, func() bool { return exists(filepath.Join(s.dir, "finished")) })
		s.say("daemon finished its script: %v", err == nil)
		return err
	}
	done := make(chan error, 1)
	go func() { done <- s.d.Wait() }()
	select {
	case err := <-done:
		s.say("daemon finished its script")
		return err
	case <-time.After(90 * time.Second):
		return errors.New("the daemon never finished")
	}
}

func has(sub string) func(string) bool {
	return func(l string) bool { return strings.Contains(l, sub) }
}

const (
	permReq = `"method":"session/request_permission"`
	toolRun = `"status":"in_progress"`
)

// text joins the session's message chunks of one kind (agent_message_chunk, ...).
func (s *session) text(kind string) string {
	var out strings.Builder
	for _, l := range strings.Split(s.log(), "\n") {
		if !strings.HasPrefix(l, "< ") {
			continue
		}
		var m struct {
			Params struct {
				Update struct {
					SessionUpdate string
					Content       json.RawMessage
				}
			}
		}
		if json.Unmarshal([]byte(l[2:]), &m) == nil && m.Params.Update.SessionUpdate == kind {
			var c struct{ Text string }
			_ = json.Unmarshal(m.Params.Update.Content, &c)
			out.WriteString(c.Text)
		}
	}
	return out.String()
}

func (s *session) id() string {
	_, rest, _ := strings.Cut(s.log(), `"sessionId":"`)
	id, _, _ := strings.Cut(rest, `"`)
	return id
}

func (s *session) reply(id string) string {
	for _, l := range strings.Split(s.log(), "\n") {
		if strings.HasPrefix(l, "< ") && strings.Contains(l, `"id":"`+id+`"`) {
			return l[2:min(len(l), 130)]
		}
	}
	return "(none)"
}

func pids(dir string) (holder, agent int) {
	b, _ := os.ReadFile(filepath.Join(dir, "pids"))
	_, _ = fmt.Sscan(string(b), &holder, &agent)
	return holder, agent
}

func alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func stopHolder(dir string) {
	if h, _ := pids(dir); h > 1 {
		_ = syscall.Kill(h, syscall.SIGKILL)
	}
}

// children lists every descendant of pid. It reads ps, not /proc, so it works on
// macOS too.
func children(pid int) (out []int) {
	b, _ := exec.Command("ps", "-axo", "pid=,ppid=").Output()
	kids := map[int][]int{}
	for _, l := range strings.Split(string(b), "\n") {
		var c, p int
		if n, _ := fmt.Sscan(l, &c, &p); n == 2 {
			kids[p] = append(kids[p], c)
		}
	}
	for todo := []int{pid}; len(todo) > 0; todo = todo[1:] {
		out = append(out, kids[todo[0]]...)
		todo = append(todo, kids[todo[0]]...)
	}
	return out
}

const (
	essay   = "Without using any tools, write a numbered list of the integers 1 to 250, one per line, each followed by a colon and its English name. No other text."
	touch   = "Use the Bash tool to run exactly this command, once: date +%s%N >> made.txt"
	slow    = "Use the Bash tool to run exactly this command, once, in the foreground: sleep 8; date +%s%N >> made.txt"
	whatNow = "Without using any tools: in one short sentence each, say (1) what I asked for before this message, and (2) how far you got with it."
)

func realCmd(args []string) error {
	fs := flag.NewFlagSet("real", flag.ExitOnError)
	root := fs.String("root", "", "directory for state and workdirs")
	only := fs.String("only", "", "run tests whose name contains this")
	fs.StringVar(&viaJob, "launchd", "", "run the daemon as a launchd job that starts its holder this way: setsid | launchd")
	fs.StringVar(&jobTag, "tag", "", "with -launchd: added to the job labels")
	vars := fs.String("vars", "PATH,CLAUDE_CODE_EXECUTABLE", "with -launchd: the variables the job is given")
	_ = fs.Parse(args)
	jobVars = map[string]string{}
	for _, k := range strings.Split(*vars, ",") {
		if v := os.Getenv(k); v != "" {
			jobVars[k] = v
		}
	}
	for _, t := range []struct {
		name string
		run  func(root, name, cwd string) error
	}{
		{"holder-midreply", midReply},
		{"holder-permission-allow", func(r, n, c string) error { return permission(r, n, c, "allow") }},
		{"holder-permission-reject", func(r, n, c string) error { return permission(r, n, c, "reject") }},
		{"holder-midtool", midTool},
		{"holder-dropped-connection", dropped},
		{"none-midreply", func(r, n, c string) error {
			return noHolder(r, n, c, "allow", essay, "40 lines written", func(l string) bool { return strings.Contains(l, "orty") })
		}},
		{"none-permission", func(r, n, c string) error {
			return noHolder(r, n, c, "ask", touch, "permission pending", has(permReq))
		}},
		{"none-midtool", func(r, n, c string) error {
			return noHolder(r, n, c, "allow", slow, "tool running", func(l string) bool { return strings.Contains(l, "> answer-") })
		}},
	} {
		if !strings.Contains(t.name, *only) {
			continue
		}
		cwd := filepath.Join(*root, "work-"+t.name)
		if err := os.MkdirAll(cwd, 0o700); err != nil {
			return err
		}
		fmt.Println("==", t.name)
		if err := t.run(*root, t.name, cwd); err != nil {
			fmt.Println("  FAIL", err)
		} else {
			fmt.Println("  PASS")
		}
		stopHolder(filepath.Join(*root, t.name))
		if viaJob != "" {
			id := (&session{name: t.name}).jobID()
			if err := bootout(labelPrefix + id); err != nil {
				fmt.Println("  cleanup:", err)
			}
			_ = bootout(holderLabel(id)) // gone already if its holder has ended
		}
	}
	return nil
}

func made(cwd string) int {
	b, _ := os.ReadFile(filepath.Join(cwd, "made.txt"))
	return strings.Count(string(b), "\n")
}

func (s *session) exact() error {
	n, err := checkJournal(s.dir)
	if err == nil {
		s.say("%d updates applied across daemons, exactly the log", n)
	}
	return err
}

func midReply(root, name, cwd string) error {
	s, err := newSession(root, name, cwd, "-perm", "allow", essay)
	if err != nil {
		return err
	}
	s.start()
	if err := s.until("reply under way", 60*time.Second, func(string) bool { return strings.Contains(s.text("agent_message_chunk"), "orty") }); err != nil {
		return err
	}
	s.kill9()
	before := len(s.text("agent_message_chunk"))
	if err := s.until("turn ended with no daemon alive", 60*time.Second, has(`"stopReason"`)); err != nil {
		return err
	}
	s.say("%d of %d reply bytes came while it was dead", len(s.text("agent_message_chunk"))-before, len(s.text("agent_message_chunk")))
	s.start()
	if err := s.finish(); err != nil {
		return err
	}
	if got := strings.Count(s.text("agent_message_chunk"), "\n") + 1; got != 250 {
		return fmt.Errorf("%d lines in the reply", got)
	}
	return s.exact()
}

func permission(root, name, cwd, verdict string) error {
	s, err := newSession(root, name, cwd, "-perm", "ask", touch)
	if err != nil {
		return err
	}
	s.start()
	if err := s.until("permission requested", 60*time.Second, has(permReq)); err != nil {
		return err
	}
	s.kill9()
	if viaJob != "" {
		time.Sleep(25 * time.Second) // launchd may kill late
	}
	time.Sleep(5 * time.Second)
	s.start()
	time.Sleep(time.Second)
	if made(cwd) != 0 || strings.Contains(s.log(), "> answer-") {
		return errors.New("something answered before the user did")
	}
	s.say("new daemon up, request still waiting; answering %s", verdict)
	if err := os.WriteFile(filepath.Join(s.dir, "answer"), []byte(verdict), 0o600); err != nil {
		return err
	}
	if err := s.finish(); err != nil {
		return err
	}
	want := map[string]int{"allow": 1, "reject": 0}[verdict]
	s.say("the command ran %d times, want %d", made(cwd), want)
	if made(cwd) != want {
		return errors.New("wrong number of runs")
	}
	return s.exact()
}

func midTool(root, name, cwd string) error {
	s, err := newSession(root, name, cwd, "-perm", "allow", slow)
	if err != nil {
		return err
	}
	s.start()
	if err := s.until("tool allowed", 60*time.Second, has("> answer-")); err != nil {
		return err
	}
	time.Sleep(time.Second)
	s.kill9()
	if err := s.until("turn ended with no daemon alive", 60*time.Second, has(`"stopReason"`)); err != nil {
		return err
	}
	s.start()
	if err := s.finish(); err != nil {
		return err
	}
	if made(cwd) != 1 {
		return fmt.Errorf("the command ran %d times", made(cwd))
	}
	return s.exact()
}

// dropped closes the daemon's connection under it, mid-turn, by connecting
// another client: nothing may be taken for dead (herdr-core #557).
func dropped(root, name, cwd string) error {
	s, err := newSession(root, name, cwd, "-perm", "allow", essay)
	if err != nil {
		return err
	}
	s.start()
	if err := s.until("reply under way", 60*time.Second, func(string) bool { return strings.Contains(s.text("agent_message_chunk"), "orty") }); err != nil {
		return err
	}
	h, a := pids(s.dir)
	for range 10 {
		c, err := dialHolder(s.dir, 0)
		if err != nil {
			return err
		}
		time.Sleep(60 * time.Millisecond)
		_ = c.Close()
	}
	s.say("daemon's connection dropped 10 times")
	if err := s.finish(); err != nil {
		return err
	}
	if !alive(h) || !alive(a) {
		return errors.New("holder or adapter died")
	}
	return s.exact()
}

// noHolder is the alternative: the adapter dies with its client (here, by
// killing the holder, which closes its stdin), and a new adapter loads the
// session. It reports what is left rather than passing or failing.
func noHolder(root, name, cwd, perm, prompt, what string, at func(string) bool) error {
	s, err := newSession(root, name, cwd, "-perm", perm, prompt)
	if err != nil {
		return err
	}
	s.start()
	ready := func(l string) bool { return at(l) }
	if strings.Contains(what, "lines") {
		ready = func(string) bool { return at(s.text("agent_message_chunk")) }
	}
	if err := s.until(what, 60*time.Second, ready); err != nil {
		return err
	}
	if strings.Contains(what, "running") {
		time.Sleep(2 * time.Second)
	}
	h, a := pids(s.dir)
	kids := children(a)
	_ = syscall.Kill(h, syscall.SIGKILL)
	s.kill9()
	written := s.text("agent_message_chunk")
	for range 100 {
		if !alive(a) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	var left, slow []int
	for i := range 100 { // a grandchild may take a moment to notice
		left = left[:0]
		for _, k := range kids {
			if alive(k) {
				left = append(left, k)
			}
		}
		if i == 0 {
			slow = append(slow, left...)
		}
		if len(left) == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.say("adapter alive: %v; of its %d child processes %d were left at once, %d after 5 s", alive(a), len(kids), len(slow), len(left))
	for _, k := range left {
		s.say("left: %s", identity(k))
	}
	time.Sleep(10 * time.Second)
	s.say("the command ran %d times while nothing drove it", made(cwd))

	s2, err := newSession(root, name+"-loaded", cwd, "-perm", "allow", "-resume", s.id(), whatNow)
	if err != nil {
		return err
	}
	defer stopHolder(s2.dir)
	s2.start()
	if err := s2.until("session loaded", 60*time.Second, func(string) bool { return s2.reply("new") != "(none)" }); err != nil {
		return err
	}
	s2.say("load: %s", s2.reply("new"))
	back := s2.text("agent_message_chunk")
	s2.say("reply text replayed: %d of %d bytes", len(back), len(written))
	s2.say("permission re-requested on load: %v", strings.Contains(s2.log(), permReq))
	if err := s2.finish(); err != nil {
		return err
	}
	s2.say("asked what happened, it says: %s", strings.TrimSpace(strings.TrimPrefix(s2.text("agent_message_chunk"), back)))
	s2.say("the command ran %d times in all", made(cwd))
	return nil
}
