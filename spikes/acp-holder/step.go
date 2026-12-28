package main

import (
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

// A workflow step is a plain `claude -p` with no holder. These tests start one
// from a launchd job, stop the job, and see what is left of it.

const (
	longPrompt = "Without using any tools, write a numbered list of the integers 1 to 700, one per line, each followed by a colon and its English name. No other text."
	toolPrompt = "Use the Bash tool to run exactly this command, once, in the foreground: tail -f /dev/null"
	// What the process kept of its starter: variable, directory, an open file.
	probeScript = `echo "mark=$ACPH_MARK dir=$(pwd)"; if (: <&3) 2>/dev/null; then echo fd3=open; else echo fd3=closed; fi; sleep 6; echo end; exit 7`
)

func stepArgv(mode string) []string {
	if mode == "probe" {
		return []string{"/bin/sh", "-c", probeScript}
	}
	prompt := longPrompt
	if mode != "long" {
		prompt = toolPrompt
	}
	return []string{os.Getenv("CLAUDE_CODE_EXECUTABLE"), "-p", "--model", "haiku", "--output-format", "stream-json",
		"--verbose", "--allowedTools", "Bash(tail:*)", "--", prompt}
}

// stepJobCmd is the daemon: it starts the step with its output going straight to
// a file, writes down its pid, and idles.
func stepJobCmd(args []string) error {
	fs := flag.NewFlagSet("stepjob", flag.ExitOnError)
	dir := fs.String("dir", "", "")
	id := fs.String("id", "", "")
	mode := fs.String("mode", "", "")
	method := fs.String("method", "", "")
	_ = fs.Parse(args)
	argv, outPath := stepArgv(*mode), filepath.Join(*dir, "out")
	if err := os.Chdir(*dir); err != nil {
		return err
	}
	switch *method {
	case "setsid":
		out, err := os.Create(outPath)
		if err != nil {
			return err
		}
		extra, err := os.Open("/dev/null")
		if err != nil {
			return err
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = out, os.Stderr, []*os.File{extra}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // before exec, so there is no gap to be killed in
		if err := cmd.Start(); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(*dir, "step.pid"), fmt.Append(nil, cmd.Process.Pid), 0o600); err != nil {
			return err
		}
	case "launchd":
		// Not LaunchOnlyOnce: a job that stays loaded keeps the exit status.
		p := plist{label: holderLabel(*id), args: argv, env: keptEnv(), stdout: outPath, stderr: filepath.Join(*dir, "step.stderr")}
		path := filepath.Join(*dir, "step.plist")
		if err := errors.Join(p.write(path), bootstrap(path)); err != nil {
			return err
		}
	}
	time.Sleep(time.Hour) // not select{}: Go ends a program that can never wake
	return nil
}

func printField(label, field string) string {
	out, _ := launchctl("print", domain()+"/"+label)
	for _, l := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), field+" = "); ok {
			return v
		}
	}
	return ""
}

func runStep(root, id, mode, method string) (string, error) {
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	self, _ := os.Executable()
	env := keptEnv()
	env["ACPH_MARK"] = "yes"
	label, outPath := labelPrefix+id, filepath.Join(dir, "out")
	p := plist{label: label, args: []string{self, "stepjob", "-dir", dir, "-id", id, "-mode", mode, "-method", method},
		env: env, stderr: filepath.Join(dir, "daemon.stderr")}
	path := filepath.Join(dir, "daemon.plist")
	if err := errors.Join(p.write(path), bootstrap(path)); err != nil {
		return "", err
	}
	pid := 0
	defer func() { _ = bootout(label); _ = bootout(holderLabel(id)) }()
	output := func() string { b, _ := os.ReadFile(outPath); return string(b) }
	if err := poll("the step to start", 20*time.Second, func() bool {
		if pid = readPid(filepath.Join(dir, "step.pid")); method == "launchd" {
			_, _ = fmt.Sscan(printField(holderLabel(id), "pid"), &pid)
		}
		// launchd's stub, xpcproxy, has the pid for a moment before the step does.
		return pid > 0 && identity(pid) != "" && !strings.Contains(identity(pid), "xpcproxy")
	}); err != nil {
		return "", err
	}
	was := identity(pid)
	running := func() bool { return identity(pid) == was }
	stopDaemon := func() error {
		d := 0
		_, _ = fmt.Sscan(printField(label, "pid"), &d)
		if !alive(d) || !running() {
			return errors.New("daemon or step was not running before the bootout")
		}
		if err := bootout(label); err != nil {
			return err
		}
		if alive(d) {
			return errors.New("the daemon outlived its bootout")
		}
		return nil
	}

	switch mode {
	case "probe":
		time.Sleep(time.Second)
		if err := stopDaemon(); err != nil {
			return "", err
		}
		if err := poll("the step to end", 20*time.Second, func() bool { return !running() }); err != nil {
			return "", err
		}
		time.Sleep(time.Second)
		return fmt.Sprintf("%s; exit status known to launchd: %q", strings.Join(strings.Fields(strings.ReplaceAll(output(), dir, "<dir>")), " "),
			printField(holderLabel(id), "last exit code")), nil
	case "long":
		if err := poll("the reply to start", 40*time.Second, func() bool { return strings.Contains(output(), `"subtype":"init"`) }); err != nil {
			return "", err
		}
		time.Sleep(3 * time.Second)
		if strings.Contains(output(), `"type":"result"`) {
			return "", errors.New("it finished before the job was stopped")
		}
		t := time.Now()
		if err := stopDaemon(); err != nil {
			return "", err
		}
		if err := poll("the step to end", 120*time.Second, func() bool { return !running() }); err != nil {
			return "", err
		}
		after := time.Since(t).Round(time.Second)
		lines := strings.Split(strings.TrimSpace(output()), "\n")
		last := lines[len(lines)-1]
		return fmt.Sprintf("ran %s past the bootout; last line is a result: %v, success: %v", after,
			strings.Contains(last, `"type":"result"`), strings.Contains(last, `"is_error":false`)), nil
	}
	// tool and kill9: stop the step while a command runs under it.
	var kids []int
	tail := 0
	if err := poll("the command to run", 60*time.Second, func() bool {
		kids = children(pid)
		for _, k := range kids {
			if strings.HasSuffix(identity(k), " tail -f /dev/null") {
				tail = k
			}
		}
		return tail > 0
	}); err != nil {
		return "", err
	}
	time.Sleep(time.Second)
	kids = children(pid)
	res := fmt.Sprintf("pid/ppid/pgid/sid: claude %s, tail %s; %d descendants", ids(pid), ids(tail), len(kids))
	if err := stopDaemon(); err != nil {
		return "", err
	}
	time.Sleep(5 * time.Second)
	res += fmt.Sprintf("; 5 s after bootout of the daemon claude alive: %v", running())
	who := map[int]string{}
	for _, k := range kids {
		who[k] = identity(k)
	}
	if mode == "kill9" { // claude gets no chance to stop its command
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	} else if method == "launchd" {
		_ = bootout(holderLabel(id))
	} else {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
	time.Sleep(6 * time.Second)
	left, names := 0, ""
	for k, w := range who {
		if w != "" && identity(k) == w {
			left++
			if strings.HasSuffix(w, "tail -f /dev/null") {
				names = " (the command among them)"
			}
			_ = syscall.Kill(k, syscall.SIGKILL)
		}
	}
	return res + fmt.Sprintf("; stopped: claude alive %v, descendants left %d%s", running(), left, names), nil
}

func stepsCmd(args []string) error {
	fs := flag.NewFlagSet("steps", flag.ExitOnError)
	root := fs.String("root", "", "short, empty directory for state")
	only := fs.String("only", "", "probe | long | tool | kill9, or all")
	_ = fs.Parse(args)
	out := make(chan string)
	n := 0
	for _, method := range []string{"setsid", "launchd"} {
		for _, mode := range []string{"probe", "long", "long", "long", "tool", "tool", "tool", "kill9", "kill9", "kill9"} {
			if *only != "" && mode != *only {
				continue
			}
			id := fmt.Sprintf("step%d", n)
			n++
			go func() {
				res, err := runStep(*root, id, mode, method)
				if err != nil {
					res += " ERROR " + err.Error()
				}
				out <- fmt.Sprintf("%-8s %-6s %s", method, mode, res)
			}()
		}
	}
	for range n {
		fmt.Println(<-out)
	}
	return nil
}
