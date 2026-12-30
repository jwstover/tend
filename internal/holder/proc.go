package holder

// The process table, from /proc where there is one and from ps elsewhere.

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type proc struct {
	pid, ppid int
	zombie    bool
	start     string // when it was started
}

func statOf(pid int) (proc, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return proc{}, false
	}
	// Fields after the command name, which may itself hold spaces: state,
	// ppid, and the start time twentieth.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return proc{}, false
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 20 {
		return proc{}, false
	}
	ppid, _ := strconv.Atoi(f[1])
	return proc{pid: pid, ppid: ppid, zombie: f[0] == "Z", start: f[19]}, true
}

var hasProc = exists("/proc/self/stat")

// processes lists the machine's processes.
func processes() []proc {
	var out []proc
	if hasProc {
		dirs, _ := filepath.Glob("/proc/[0-9]*")
		for _, d := range dirs {
			pid, err := strconv.Atoi(filepath.Base(d))
			if err != nil {
				continue
			}
			if p, ok := statOf(pid); ok {
				out = append(out, p)
			}
		}
		return out
	}
	b, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,stat=,lstart=").Output()
	if err != nil {
		return nil
	}
	for line := range strings.Lines(string(b)) {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		out = append(out, proc{pid: pid, ppid: ppid, zombie: strings.HasPrefix(f[2], "Z"),
			start: strings.Join(f[3:], " ")})
	}
	return out
}

// startOf is when the process pid was started, "" when there is none (a
// zombie counts as none).
func startOf(pid int) string {
	if hasProc {
		if p, ok := statOf(pid); ok && !p.zombie {
			return p.start
		}
		return ""
	}
	b, err := exec.Command("ps", "-o", "stat=,lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	f := strings.Fields(string(b))
	if len(f) < 2 || strings.HasPrefix(f[0], "Z") {
		return ""
	}
	return strings.Join(f[1:], " ") // as processes has it
}

// is reports whether pid is still the process that started at start.
func is(pid int, start string) bool {
	return pid > 0 && start != "" && startOf(pid) == start
}

// descendants are the processes below root, by parent.
func descendants(all []proc, root int) []proc {
	children := map[int][]proc{}
	for _, p := range all {
		children[p.ppid] = append(children[p.ppid], p)
	}
	var out []proc
	for queue := []int{root}; len(queue) > 0; queue = queue[1:] {
		for _, c := range children[queue[0]] {
			if c.pid != root {
				out = append(out, c)
				queue = append(queue, c.pid)
			}
		}
	}
	return out
}

// signalAll signals every process of procs that still runs.
func signalAll(procs []proc, sig syscall.Signal) {
	for _, p := range procs {
		if !p.zombie && is(p.pid, p.start) {
			_ = syscall.Kill(p.pid, sig)
		}
	}
}

func anyRunning(procs []proc) bool {
	for _, p := range procs {
		if !p.zombie && is(p.pid, p.start) {
			return true
		}
	}
	return false
}
