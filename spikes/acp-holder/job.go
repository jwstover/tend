package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Everything here is about launchd (macOS): `job` is the daemon as a launchd
// job, which starts its own holder, and `launch` is a short-lived job that
// starts that daemon and leaves.

const labelPrefix = "com.github.jwstover.tend.spike."

// build differs between two builds of this program, for the upgrade test.
var build = "1"

type plist struct {
	label     string
	args      []string
	env       map[string]string
	cwd       string
	stdout    string
	stderr    string
	abandon   bool // AbandonProcessGroup
	keepAlive bool
	once      bool // LaunchOnlyOnce
	exitTime  int  // ExitTimeOut, 0 for launchd's default
}

func esc(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (p plist) write(path string) error {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
`)
	str := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "<key>%s</key><string>%s</string>\n", k, esc(v))
		}
	}
	yes := func(k string, v bool) {
		if v {
			fmt.Fprintf(&b, "<key>%s</key><true/>\n", k)
		}
	}
	str("Label", p.label)
	b.WriteString("<key>ProgramArguments</key><array>\n")
	for _, a := range p.args {
		fmt.Fprintf(&b, "<string>%s</string>\n", esc(a))
	}
	b.WriteString("</array>\n<key>EnvironmentVariables</key><dict>\n")
	for k, v := range p.env {
		str(k, v)
	}
	b.WriteString("</dict>\n")
	str("WorkingDirectory", p.cwd)
	str("StandardOutPath", p.stdout)
	str("StandardErrorPath", p.stderr)
	yes("RunAtLoad", true)
	yes("AbandonProcessGroup", p.abandon)
	yes("KeepAlive", p.keepAlive)
	yes("LaunchOnlyOnce", p.once)
	if p.exitTime > 0 {
		fmt.Fprintf(&b, "<key>ExitTimeOut</key><integer>%d</integer>\n", p.exitTime)
	}
	b.WriteString("</dict></plist>\n")
	return os.WriteFile(path, b.Bytes(), 0o600) // it can hold secrets from the environment
}

func domain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func launchctl(args ...string) (string, error) {
	out, err := exec.Command("launchctl", args...).CombinedOutput()
	if err != nil {
		err = fmt.Errorf("launchctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), err
}

func loaded(label string) bool {
	_, err := launchctl("print", domain()+"/"+label)
	return err == nil
}

func bootstrap(path string) (err error) {
	for range 10 { // it fails while an earlier job of that label is still going
		if _, err = launchctl("bootstrap", domain(), path); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return err
}

// bootout removes a job and waits until launchd has forgotten it.
func bootout(label string) error {
	_, err := launchctl("bootout", domain()+"/"+label)
	for range 80 {
		if !loaded(label) {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errors.Join(errors.New("still loaded"), err)
}

// keptEnv is what a holder's own launchd job must be told: launchd starts it
// with launchd's environment, not the daemon's.
func keptEnv() map[string]string {
	env := map[string]string{}
	for _, k := range []string{"PATH", "CLAUDE_CODE_EXECUTABLE"} {
		if v := os.Getenv(k); v != "" {
			env[k] = v
		}
	}
	return env
}

func holderLabel(id string) string { return labelPrefix + id + ".holder" }

// startHolderBy starts a holder by one of the methods under test.
func startHolderBy(method, id, dir string, argv []string) error {
	switch method {
	case "setsid":
		return startHolder(dir, argv)
	case "spawn-setsid": // the new session exists before the holder's first instruction
		return spawnHolder(dir, argv, &syscall.SysProcAttr{Setsid: true})
	case "plain":
		_ = os.Setenv("ACPH_NO_SETSID", "1") // this process has no other use for it
		return startHolder(dir, argv)
	case "launchd":
		self, err := os.Executable()
		if err != nil {
			return err
		}
		path := filepath.Join(dir, "holder.plist")
		p := plist{label: holderLabel(id), args: append([]string{self, "hold", dir}, argv...), env: keptEnv(),
			cwd: dir, stderr: filepath.Join(dir, "holder.stderr"), once: true}
		if err := p.write(path); err != nil {
			return err
		}
		return bootstrap(path)
	}
	return fmt.Errorf("unknown method %q", method)
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// jobCmd is the daemon as launchd runs it. Its state directory says whether a
// holder was ever started; one that is gone is reported, never replaced.
func jobCmd(args []string) error {
	fs := flag.NewFlagSet("job", flag.ExitOnError)
	dir := fs.String("dir", "", "state directory")
	id := fs.String("id", "", "names the holder's own job")
	cwd := fs.String("cwd", "", "the agent's working directory")
	perm := fs.String("perm", "ask", "allow | reject | ask")
	method := fs.String("method", "setsid", "plain | setsid | spawn-setsid | launchd")
	agent := fs.String("agent", "", "agent command, separated by |")
	stubborn := fs.Bool("stubborn", false, "ignore SIGTERM")
	_ = fs.Parse(args)
	if *stubborn {
		// Notify, not Ignore: an ignored signal would stay ignored in the holder.
		signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM)
	}
	_ = os.WriteFile(filepath.Join(*dir, "daemon.pid"), fmt.Append(nil, os.Getpid()), 0o600)
	fmt.Fprintf(os.Stderr, "daemon %d, build %s\n", os.Getpid(), build)
	for _, v := range os.Environ() {
		k, _, _ := strings.Cut(v, "=")
		fmt.Fprintf(os.Stderr, "has %s\n", k) // names only
	}
	if !exists(filepath.Join(*dir, logName)) {
		if err := startHolderBy(*method, *id, *dir, strings.Split(*agent, "|")); err != nil {
			return err
		}
		if err := waitFor(filepath.Join(*dir, sockName)); err != nil {
			return err
		}
	} else {
		h, _ := pids(*dir)
		c, err := dialHolder(*dir, 0)
		if err != nil || !alive(h) {
			return fmt.Errorf("the holder (%d) is gone: %v", h, err)
		}
		_ = c.Close()
	}
	if err := daemonCmd(*dir, *cwd, *perm, "", fs.Args()); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(*dir, "finished"), nil, 0o600)
}

// launchCmd starts `job` as a detached process (or, as a control, a plain
// child), waits for the file "go", and exits, like tend's every-minute job.
func launchCmd(args []string) error {
	fs := flag.NewFlagSet("launch", flag.ExitOnError)
	dir := fs.String("dir", "", "state directory")
	plain := fs.Bool("plain", false, "start the daemon without setsid")
	_ = fs.Parse(args)
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, append([]string{"job"}, fs.Args()...)...)
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: !*plain}
	if err := cmd.Start(); err != nil {
		return err
	}
	for !exists(filepath.Join(*dir, "go")) {
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// --- the matrix ---

type combo struct {
	method  string // plain | setsid | spawn-setsid | launchd
	abandon bool
	way     string
}

var ways = []string{"bootout", "forced", "kickstart", "kill9", "kill9-keepalive", "upgrade-rename", "upgrade-inplace", "launcher", "launcher-plain"}

func (c combo) methodName() string {
	if c.abandon {
		return c.method + "+abandon"
	}
	return c.method
}

// identity is a process that a reused pid cannot pass for.
func identity(pid int) string {
	b, _ := exec.Command("ps", "-o", "lstart=,command=", "-p", fmt.Sprint(pid)).Output()
	return strings.TrimSpace(string(b))
}

func ids(pid int) string {
	pg, _ := syscall.Getpgid(pid)
	var pp int
	b, _ := exec.Command("ps", "-o", "ppid=", "-p", fmt.Sprint(pid)).Output()
	_, _ = fmt.Sscan(string(b), &pp)
	sid, _, _ := syscall.Syscall(syscall.SYS_GETSID, uintptr(pid), 0, 0)
	return fmt.Sprintf("%d/%d/%d/%d", pid, pp, pg, int(sid))
}

func readPid(path string) (pid int) {
	b, _ := os.ReadFile(path)
	_, _ = fmt.Sscan(string(b), &pid)
	return pid
}

func poll(what string, limit time.Duration, ok func() bool) error {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if ok() {
			return nil
		}
	}
	return fmt.Errorf("timed out waiting for: %s", what)
}

func copyFile(from, to string) error {
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, b, 0o755) // truncates and writes in place if it exists
}

const comboTurns = 2

// runCombo does one run and returns what happened to daemon, holder and agent.
func runCombo(root, id, newBin string, c combo, wait time.Duration) (result string, err error) {
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	self, _ := os.Executable()
	// An upgrade gets a copy of its own to replace. Only then: macOS scans a new
	// binary for about a second when it first runs, one at a time.
	bin, agentBin := self, self
	if strings.HasPrefix(c.way, "upgrade") {
		bin = filepath.Join(dir, "acph")
		if err := copyFile(self, bin); err != nil {
			return "", err
		}
	}
	label, got := labelPrefix+id, filepath.Join(dir, "got")
	job := []string{"-dir", dir, "-id", id, "-cwd", dir, "-method", c.method, "-agent", agentBin + "|fake|" + got}
	p := plist{label: label, abandon: c.abandon, stderr: filepath.Join(dir, "daemon.stderr")}
	if c.way == "forced" {
		p.exitTime = 3
		job = append(job, "-stubborn")
	}
	p.keepAlive = c.way == "kill9-keepalive"
	for i := range comboTurns {
		job = append(job, fmt.Sprintf("turn %d", i))
	}
	launcher := strings.HasPrefix(c.way, "launcher")
	if launcher {
		p.args = []string{bin, "launch", "-dir", dir}
		if c.way == "launcher-plain" {
			p.args = append(p.args, "-plain")
		}
		p.args = append(append(p.args, "--"), job...)
	} else {
		p.args = append([]string{bin, "job"}, job...)
	}
	path := filepath.Join(dir, "daemon.plist")
	if err := p.write(path); err != nil {
		return "", err
	}
	daemonPid := func() int { return readPid(filepath.Join(dir, "daemon.pid")) }
	defer func() {
		_ = os.WriteFile(filepath.Join(dir, "go"), nil, 0o600)
		h, a := pids(dir)
		d := daemonPid()
		_ = bootout(label)
		if c.method == "launchd" {
			_ = bootout(holderLabel(id))
		}
		for _, pid := range []int{d, h, a} { // ours only: the state directory is in each command line
			if pid > 1 && strings.Contains(identity(pid), dir) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}()
	if err := bootstrap(path); err != nil {
		return "", err
	}
	logPath := filepath.Join(dir, logName)
	if err := poll("a pending permission", 90*time.Second, func() bool {
		b, _ := os.ReadFile(logPath)
		return bytes.Contains(b, []byte("request_permission"))
	}); err != nil {
		return "", err
	}
	time.Sleep(500 * time.Millisecond)
	d, h, a := func() (int, int, int) { h, a := pids(dir); return daemonPid(), h, a }()
	dWas, hWas, aWas := identity(d), identity(h), identity(a)
	if dWas == "" || hWas == "" || aWas == "" {
		return "", errors.New("something was not running before the test")
	}
	before := fmt.Sprintf("pid/ppid/pgid/sid daemon %s holder %s agent %s", ids(d), ids(h), ids(a))

	switch c.way {
	case "bootout", "forced":
		err = bootout(label)
	case "kickstart":
		_, err = launchctl("kickstart", "-k", domain()+"/"+label)
	case "kill9", "kill9-keepalive":
		err = syscall.Kill(d, syscall.SIGKILL)
	case "upgrade-rename", "upgrade-inplace":
		if err = bootout(label); err != nil {
			break
		}
		if c.way == "upgrade-rename" {
			err = errors.Join(copyFile(newBin, bin+".new"), os.Rename(bin+".new", bin))
		} else {
			err = copyFile(newBin, bin)
		}
		if err == nil {
			err = bootstrap(path) // the new daemon meets the old holder at once
		}
	case "launcher", "launcher-plain":
		err = os.WriteFile(filepath.Join(dir, "go"), nil, 0o600)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", c.way, err)
	}
	time.Sleep(wait)
	state := func(name string, pid int, was string) string {
		if identity(pid) == was {
			return name + " alive"
		}
		return name + " DIED"
	}
	result = strings.Join([]string{state("daemon", d, dWas), state("holder", h, hWas), state("agent", a, aWas)}, ", ")
	if strings.Contains(result, "holder DIED") || strings.Contains(result, "agent DIED") {
		return result + " | " + before, nil
	}
	// A new daemon must be able to finish the conversation.
	switch c.way {
	case "upgrade-inplace":
		if daemonPid() != d {
			result += ", new daemon started"
			break
		}
		out, _ := launchctl("print", domain()+"/"+label)
		why := "?"
		for _, l := range strings.Split(out, "\n") {
			if strings.Contains(l, "last exit") || strings.Contains(l, "last terminating") {
				why = strings.TrimSpace(l)
			}
		}
		result += ", new daemon killed at exec (" + why + ") until replaced by rename"
		err = errors.Join(bootout(label), copyFile(newBin, bin+".new"), os.Rename(bin+".new", bin), bootstrap(path))
	case "bootout", "forced":
		err = bootstrap(path)
	case "kill9":
		_, err = launchctl("kickstart", domain()+"/"+label)
	case "launcher", "launcher-plain":
		if identity(d) == dWas {
			_ = syscall.Kill(d, syscall.SIGKILL)
		}
		err = errors.Join(bootout(label), os.Remove(filepath.Join(dir, "go")), bootstrap(path))
	}
	if err != nil {
		return result, err
	}
	if err := poll("a new daemon", 60*time.Second, func() bool { n := daemonPid(); return n != d && alive(n) }); err != nil {
		return result + " | " + before, err
	}
	if err := os.WriteFile(filepath.Join(dir, "answer"), []byte("allow"), 0o600); err != nil {
		return result, err
	}
	if err := poll("the new daemon to finish", 30*time.Second, func() bool { return exists(filepath.Join(dir, "finished")) }); err != nil {
		return result + " | " + before, err
	}
	if err := checkFuzz(dir, got, comboTurns); err != nil {
		return result, err
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "holder.stderr")); len(b) > 0 {
		return result, fmt.Errorf("holder complained: %s", b)
	}
	result += ", resumed exactly"
	if c.method == "launchd" { // the agent ends: does launchd leave the holder's job alone?
		_ = syscall.Kill(a, syscall.SIGTERM)
		time.Sleep(12 * time.Second) // launchd's restart throttle is 10 s
		// LaunchOnlyOnce makes launchd forget the job when it ends.
		if n, _ := pids(dir); loaded(holderLabel(id)) || n != h || alive(h) {
			return result, errors.New("the holder's job is still there after its agent ended")
		}
		result += ", holder job gone by itself"
	}
	return result + " | " + before, nil
}

func matrixCmd(args []string) error {
	fs := flag.NewFlagSet("matrix", flag.ExitOnError)
	root := fs.String("root", "", "short, empty directory for state")
	newBin := fs.String("new", "", "a different build of this program, for the upgrades")
	reps := fs.Int("reps", 3, "runs of each combination")
	only := fs.String("only", "", "way to run, or all")
	method := fs.String("method", "", "method to run, or all")
	wait := fs.Duration("wait", 30*time.Second, "how long launchd gets to kill late")
	_ = fs.Parse(args)
	var combos []combo
	for _, m := range []combo{{method: "plain"}, {method: "setsid"}, {method: "spawn-setsid"}, {method: "plain", abandon: true}, {method: "setsid", abandon: true}, {method: "launchd"}} {
		for _, w := range ways {
			if (*only == "" || w == *only) && (*method == "" || m.methodName() == *method) {
				combos = append(combos, combo{m.method, m.abandon, w})
			}
		}
	}
	tally := map[string][]string{}
	out := make(chan string)
	for i := range *reps * len(combos) { // all at once, started 60 ms apart; they only sleep
		go func() {
			time.Sleep(time.Duration(i) * 60 * time.Millisecond)
			c := combos[i%len(combos)]
			res, err := runCombo(*root, fmt.Sprintf("m%d", i), *newBin, c, *wait)
			short, detail, _ := strings.Cut(res, " | ")
			if err != nil {
				short += " ERROR " + err.Error()
			}
			out <- fmt.Sprintf("%-15s %-15s | %s | %s", c.methodName(), c.way, short, detail)
		}()
	}
	for range *reps * len(combos) {
		l := <-out
		fmt.Println(l)
		f := strings.SplitN(l, " | ", 3)
		tally[f[0]] = append(tally[f[0]], f[1])
	}
	fmt.Println("\n== summary")
	var keys []string
	for k := range tally {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		n := map[string]int{}
		for _, s := range tally[k] {
			n[s]++
		}
		for s, c := range n {
			fmt.Printf("%s %dx %s\n", k, c, s)
		}
	}
	return nil
}
