package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
)

// The holder owns one agent's stdin and stdout and nothing else. It does not
// parse ACP. Everything that crosses either pipe is one record in one
// append-only log, and the log is the protocol:
//
//	< <json>\n          a line the agent wrote
//	> <key> <json>\n    a line a daemon sent, under a key it chose
//	! <text>\n          the agent exited
//
// A daemon connects, says which log offset it has applied, and gets the log
// from there on, then live. It sends "<key> <json>\n". A key already in the log
// is ignored, so resending after a crash is safe, and a daemon learns that its
// line was taken by seeing it come back in the log.
//
// The agent's output goes to the file whether or not anyone is connected, and a
// reader follows the file. So a slow, stuck or dead daemon never blocks the
// agent, and no output is dropped.

const (
	logName  = "agent.log"
	sockName = "sock"
)

type holder struct {
	mu   sync.Mutex
	more *sync.Cond // the log grew, or the reader changed
	log  *os.File
	size int64
	keys map[string]bool
	in   [][]byte // to the agent's stdin; unbounded, so an agent that stops reading blocks only itself
	gen  int      // the newest connection wins
	done bool
}

func (h *holder) append(rec []byte) {
	// The caller holds mu. One write per record.
	n, err := h.log.Write(rec)
	if err != nil {
		fmt.Fprintln(os.Stderr, "holder: log:", err)
		os.Exit(1) // without a log there is no contract; the agent sees EOF
	}
	h.size += int64(n)
	h.more.Broadcast()
}

func holdCmd(dir string, argv []string) error {
	// A holder outlives whoever started it.
	if os.Getenv("ACPH_NO_SETSID") == "" { // set only as the control in the launchd tests
		_, _ = syscall.Setsid()
	}
	logf, err := os.OpenFile(filepath.Join(dir, logName), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	h := &holder{log: logf, keys: map[string]bool{}}
	h.more = sync.NewCond(&h.mu)

	cmd := exec.Command(argv[0], argv[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if cmd.Stderr, err = os.Create(filepath.Join(dir, "agent.stderr")); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = os.WriteFile(filepath.Join(dir, "pids"), fmt.Appendf(nil, "%d %d", os.Getpid(), cmd.Process.Pid), 0o600)

	l, err := net.Listen("unix", filepath.Join(dir, sockName))
	if err != nil {
		return err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go h.serve(c)
		}
	}()
	go func() {
		for {
			h.mu.Lock()
			for len(h.in) == 0 {
				h.more.Wait()
			}
			line := h.in[0]
			h.in = h.in[1:]
			h.mu.Unlock()
			if _, err := stdin.Write(line); err != nil {
				fmt.Fprintln(os.Stderr, "holder: stdin:", err)
			}
		}
	}()

	r := bufio.NewReaderSize(stdout, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			h.mu.Lock()
			h.append(append([]byte("< "), line...))
			h.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
	err = cmd.Wait()
	h.mu.Lock()
	h.append(fmt.Appendf(nil, "! %v\n", errors.Join(err)))
	h.done = true
	h.mu.Unlock()
	return nil // the log stays on disk for a daemon that comes back later
}

func (h *holder) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReaderSize(c, 1<<16)
	first, err := r.ReadBytes('\n')
	if err != nil {
		return
	}
	var hello struct{ From int64 }
	if json.Unmarshal(first, &hello) != nil {
		return
	}
	h.mu.Lock()
	h.gen++
	gen := h.gen
	h.more.Broadcast() // an older reader lets go
	h.mu.Unlock()

	gone := make(chan struct{})
	go func() {
		defer close(gone)
		h.follow(c, hello.From, gen)
	}()
	for {
		line, err := r.ReadBytes('\n')
		if err != nil { // a half line at the end is dropped here: it never reaches the agent
			break
		}
		key, body, ok := bytes.Cut(line, []byte(" "))
		if !ok {
			continue
		}
		h.mu.Lock()
		if h.gen == gen && !h.done && !h.keys[string(key)] {
			h.keys[string(key)] = true
			h.in = append(h.in, body) // in log order: still under mu
			h.append(append([]byte("> "), line...))
		}
		h.mu.Unlock()
	}
	_ = c.Close()
	h.mu.Lock()
	h.more.Broadcast()
	h.mu.Unlock()
	<-gone
}

// follow copies the log from offset from to c, then keeps up with it.
func (h *holder) follow(c net.Conn, from int64, gen int) {
	f, err := os.Open(h.log.Name())
	if err != nil {
		return
	}
	defer f.Close()
	for {
		h.mu.Lock()
		for h.size <= from && h.gen == gen && !h.done {
			h.more.Wait()
		}
		size, mine, done := h.size, h.gen == gen, h.done
		h.mu.Unlock()
		if !mine {
			_ = c.Close()
			return
		}
		n, err := io.Copy(c, io.NewSectionReader(f, from, size-from))
		from += n
		if err != nil || (done && from >= size) {
			_ = c.Close()
			return
		}
	}
}
