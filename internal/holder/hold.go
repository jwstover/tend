package holder

// The holder process itself.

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
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/jwstover/tend/internal/wire"
)

const (
	// stopGrace is how long the agent's processes have between SIGTERM and
	// SIGKILL. It is inside the 5s a stopped scope allows.
	stopGrace = 3 * time.Second
	// drainWait bounds reading what the agent wrote before it went, and
	// sending a connected daemon the end of the log.
	drainWait    = 2 * time.Second
	exitSettle   = 100 * time.Millisecond
	helloTimeout = 10 * time.Second
	lockRetry    = 2 * time.Second
	tickEvery    = time.Second
	reserveSize  = 64 << 10
	maxStderr    = 1 << 20
)

type holder struct {
	dir string

	mu     sync.Mutex
	more   *sync.Cond // the log grew, the reader changed or left, or input arrived
	file   *os.File
	out    io.Writer // file, but for tests that fill the disk
	size   int64     // the end of the last whole record
	keys   map[string]bool
	in     [][]byte  // to the agent's stdin; unbounded, so an agent that stops reading blocks only itself
	cur    *peer     // the newest connection wins
	broken error     // the log could not be written; nothing more is
	tail   []byte    // an end record there was no room for
	done   bool      // nothing more will be logged
	closed bool      // no more connections are taken
	failed chan bool // closed when broken is set

	readers sync.WaitGroup // followers
}

type peer struct {
	net.Conn
	gone bool
}

// Run is `tend hold <dir>`: it runs the agent that dir's spec describes and
// returns once the session is over. A directory is run at most once. The
// log stays for the daemon to read; Remove deletes it.
func Run(dir string) error { return run(dir, nil) }

// run is Run, with wrap around the log's writer for tests.
func run(dir string, wrap func(io.Writer) io.Writer) error {
	var s spec
	if err := readJSON(inDir(dir, specFile), &s); err != nil {
		return fmt.Errorf("reading the spec: %w", err)
	}
	lock, err := lockDir(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	// The exclusive create is what makes a directory run once, however
	// many holders are started for it.
	file, err := os.OpenFile(inDir(dir, logFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("creating the log: %w", err)
	}
	defer file.Close()

	h := &holder{dir: dir, file: file, out: file, keys: map[string]bool{}, failed: make(chan bool)}
	if wrap != nil {
		h.out = wrap(file)
	}
	h.more = sync.NewCond(&h.mu)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	// Caught, not ignored: the agent would inherit an ignored signal.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)

	reaper := subreaper()
	me := pids{Protocol: ProtocolVersion, PID: os.Getpid(), Start: startOf(os.Getpid())}
	if err := writeJSON(inDir(dir, pidFile), me); err != nil {
		return h.startFailed(err)
	}
	if err := os.WriteFile(inDir(dir, reserveFile), bytes.Repeat([]byte{'.'}, reserveSize), 0o600); err != nil {
		return h.startFailed(err)
	}
	listener, err := listen(s.Socket)
	if err != nil {
		return h.startFailed(err)
	}
	go h.accept(listener)

	a, err := h.startAgent(s)
	if err != nil {
		err = h.startFailed(err)
		h.shutDown(listener, s.Socket)
		return err
	}
	me.AgentPID, me.AgentStart = a.cmd.Process.Pid, startOf(a.cmd.Process.Pid)
	if err := writeJSON(inDir(dir, pidFile), me); err != nil {
		h.fail(err)
	}

	end := End{Reason: ReasonExited}
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()
wait:
	for {
		select {
		case err := <-a.exited:
			a.exited <- err
			// A stop signals the agent too, which may be seen first.
			select {
			case <-stop:
				end.Reason = ReasonStopped
			case <-time.After(exitSettle):
			}
			break wait
		case <-stop:
			end.Reason = ReasonStopped
			break wait
		case <-h.failed:
			break wait
		case <-tick.C:
			if reaper {
				reap(a.cmd.Process.Pid)
			}
			// A cleared runtime directory takes the socket with it.
			if !exists(s.Socket) {
				if l, err := listen(s.Socket); err == nil {
					listener.Close()
					listener = l
					go h.accept(listener)
				}
			}
		}
	}

	h.killAgent(a.cmd.Process.Pid, reaper)
	waitErr := <-a.exited
	a.drain()
	if end.Reason == ReasonExited && waitErr != nil {
		end.Detail = waitErr.Error()
		end.ExitCode = a.cmd.ProcessState.ExitCode()
	}
	h.finish(end)
	h.shutDown(listener, s.Socket)
	return nil
}

// lockDir takes the directory's lock, which says the holder lives. A daemon
// looking holds it for an instant, so a failure is tried again.
func lockDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(inDir(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening the lock: %w", err)
	}
	deadline := time.Now().Add(lockRetry)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("locking %s: %w", dir, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func listen(path string) (*net.UnixListener, error) {
	if err := wire.EnsureDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	_ = os.Remove(path)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listening on %s: %w", path, err)
	}
	l.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

type agentProc struct {
	cmd     *exec.Cmd
	exited  chan error
	outputs []*os.File // the read ends of stdout and stderr
	read    sync.WaitGroup
}

// startAgent starts the agent in a process group of its own, on pipes this
// process owns, and copies them to the log and the stderr file.
func (h *holder) startAgent(s spec) (*agentProc, error) {
	var ends []*os.File
	pipe := func() (r, w *os.File, err error) {
		r, w, err = os.Pipe()
		ends = append(ends, r, w)
		return r, w, err
	}
	closeAll := func() {
		for _, f := range ends {
			if f != nil {
				f.Close()
			}
		}
	}
	inR, inW, err1 := pipe()
	outR, outW, err2 := pipe()
	errR, errW, err3 := pipe()
	if err := errors.Join(err1, err2, err3); err != nil {
		closeAll()
		return nil, err
	}
	stderr, err := os.OpenFile(inDir(h.dir, stderrFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		closeAll()
		return nil, err
	}
	cmd := exec.Command(s.Argv[0], s.Argv[1:]...)
	cmd.Dir = s.Cwd
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		closeAll()
		stderr.Close()
		return nil, err
	}
	inR.Close()
	outW.Close()
	errW.Close()

	a := &agentProc{cmd: cmd, exited: make(chan error, 1), outputs: []*os.File{outR, errR}}
	go func() { a.exited <- cmd.Wait() }()
	a.read.Add(2)
	go func() {
		defer a.read.Done()
		r := bufio.NewReaderSize(outR, 1<<16)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return // a half line at the end is dropped
			}
			h.mu.Lock()
			h.append(append([]byte("< "), line...))
			h.mu.Unlock()
		}
	}()
	go func() {
		defer a.read.Done()
		defer stderr.Close()
		keepRecent(stderr, errR)
	}()
	go h.feed(inW)
	return a, nil
}

// keepRecent copies r to f, starting f over when it has grown large. A full
// disk loses stderr and nothing else.
func keepRecent(f *os.File, r io.Reader) {
	buf := make([]byte, 32<<10)
	size := 0
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if size+n > maxStderr && f.Truncate(0) == nil {
				size = 0
			}
			w, _ := f.Write(buf[:n])
			size += w
		}
		if err != nil {
			return
		}
	}
}

// drain reads what is left of the agent's output. Something that escaped
// the kill and still holds a pipe is not waited for.
func (a *agentProc) drain() {
	done := make(chan struct{})
	go func() { a.read.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(drainWait):
		for _, f := range a.outputs {
			f.Close()
		}
		<-done
	}
	for _, f := range a.outputs {
		f.Close()
	}
}

// feed writes what daemons send to the agent, in the order it was logged.
func (h *holder) feed(stdin *os.File) {
	defer stdin.Close()
	for {
		h.mu.Lock()
		for len(h.in) == 0 && !h.done {
			h.more.Wait()
		}
		if h.done {
			h.mu.Unlock()
			return
		}
		line := h.in[0]
		h.in = h.in[1:]
		h.mu.Unlock()
		if _, err := stdin.Write(line); err != nil {
			fmt.Fprintln(os.Stderr, "holder: stdin:", err)
		}
	}
}

// killAgent ends the agent and everything it started. Agents run commands
// in sessions of their own, which a signal to the agent's group misses, so
// the processes are listed before any of them is signalled.
func (h *holder) killAgent(agent int, reaper bool) {
	root := agent
	if reaper {
		root = os.Getpid() // orphans are ours, and all of them the agent's
	}
	procs := descendants(processes(), root)
	_ = syscall.Kill(-agent, syscall.SIGTERM)
	signalAll(procs, syscall.SIGTERM)
	deadline := time.Now().Add(stopGrace)
	for anyRunning(procs) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	// Listed again for what was started meanwhile.
	procs = append(procs, descendants(processes(), root)...)
	_ = syscall.Kill(-agent, syscall.SIGKILL)
	signalAll(procs, syscall.SIGKILL)
}

// reap collects the orphans that have exited. The agent is exec's to wait
// for.
func reap(agent int) {
	for _, p := range descendants(processes(), os.Getpid()) {
		if p.zombie && p.ppid == os.Getpid() && p.pid != agent {
			var ws syscall.WaitStatus
			_, _ = syscall.Wait4(p.pid, &ws, syscall.WNOHANG, nil)
		}
	}
}

// write adds one record to the log. A failed write may have left part of
// it, which is cut off. The caller holds mu.
func (h *holder) write(rec []byte) error {
	n, err := h.out.Write(rec)
	if err == nil && n < len(rec) {
		err = io.ErrShortWrite
	}
	if err != nil {
		_ = h.file.Truncate(h.size)
		return err
	}
	h.size += int64(n)
	h.more.Broadcast()
	return nil
}

// append logs a record while the session goes on, and reports whether it
// did. The caller holds mu. A log that cannot be written ends the session:
// without it there is no contract.
func (h *holder) append(rec []byte) bool {
	if h.broken != nil || h.done {
		return false
	}
	if err := h.write(rec); err != nil {
		h.broke(err)
		return false
	}
	return true
}

// broke records the first failure. The caller holds mu.
func (h *holder) broke(err error) {
	if h.broken != nil {
		return
	}
	h.broken = err
	close(h.failed)
	fmt.Fprintln(os.Stderr, "holder: log:", err)
}

func (h *holder) fail(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.broke(err)
}

// finish writes the end record. After a failure it says why, over end. The
// space set aside is given up for it, and should there still be none, a
// connected daemon is told all the same.
func (h *holder) finish(end End) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done {
		return
	}
	if h.broken != nil {
		end = failureEnd(h.broken, end)
	}
	_ = os.Remove(inDir(h.dir, reserveFile))
	if err := h.write(endRecord(end)); err != nil {
		h.broke(err)
		h.tail = endRecord(failureEnd(h.broken, end))
	}
	h.done = true
	h.more.Broadcast()
}

// failureEnd is the end of a session that could not be recorded. A start
// that failed keeps its reason, unless it was for want of room.
func failureEnd(err error, was End) End {
	full := errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
	switch {
	case full:
		return End{Reason: ReasonDiskFull, Detail: "no room to record the session: " + err.Error()}
	case was.Reason == ReasonStartFailed:
		return was
	}
	return End{Reason: ReasonLogError, Detail: "the session could not be recorded: " + err.Error()}
}

func endRecord(end End) []byte {
	b, _ := json.Marshal(end) // strings and an int
	return append(append([]byte("! "), b...), '\n')
}

// startFailed ends a session whose agent never ran, and returns why.
func (h *holder) startFailed(err error) error {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		h.fail(err)
	}
	h.finish(End{Reason: ReasonStartFailed, Detail: err.Error()})
	return err
}

// shutDown lets a connected daemon read to the end, then closes the socket.
// A daemon that does not keep up reads the rest from the file.
func (h *holder) shutDown(l *net.UnixListener, socket string) {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	sent := make(chan struct{})
	go func() { h.readers.Wait(); close(sent) }()
	select {
	case <-sent:
	case <-time.After(drainWait):
	}
	_ = os.Remove(socket)
	l.Close()
}

func (h *holder) accept(l *net.UnixListener) {
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			fmt.Fprintln(os.Stderr, "holder: accept:", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if uid, err := wire.PeerUID(c); err != nil || uid != os.Getuid() {
			fmt.Fprintln(os.Stderr, "holder: refused a connection from another user", uid, err)
			c.Close()
			continue
		}
		go h.serve(c)
	}
}

func (h *holder) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReaderSize(c, 1<<16)
	_ = c.SetReadDeadline(time.Now().Add(helloTimeout))
	first, err := r.ReadBytes('\n')
	if err != nil {
		return
	}
	var greet hello
	if json.Unmarshal(first, &greet) != nil || greet.Protocol < minProtocol || greet.From < 0 {
		return
	}
	_ = c.SetReadDeadline(time.Time{})

	p := &peer{Conn: c}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if h.cur != nil {
		h.cur.Close() // even one stuck writing to a daemon that does not read
	}
	h.cur = p
	h.more.Broadcast()
	h.readers.Add(1)
	h.mu.Unlock()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		defer h.readers.Done()
		h.follow(p, greet.From)
	}()

	for {
		line, err := r.ReadBytes('\n')
		if err != nil { // a half line at the end is dropped here: it never reaches the agent
			break
		}
		key, body, ok := bytes.Cut(line, []byte(" "))
		if !ok || len(key) == 0 {
			continue
		}
		h.mu.Lock()
		// Logged before it is queued: the agent must never get a line a
		// daemon cannot see it got.
		if h.cur == p && !h.keys[string(key)] && h.append(append([]byte("> "), line...)) {
			h.keys[string(key)] = true
			h.in = append(h.in, body)
		}
		h.mu.Unlock()
	}
	h.mu.Lock()
	p.gone = true
	h.more.Broadcast()
	h.mu.Unlock()
	<-sent
}

// follow sends the log from offset from to p, then keeps up with it.
func (h *holder) follow(p *peer, from int64) {
	defer p.Close()
	greet, _ := json.Marshal(hello{Protocol: ProtocolVersion, From: from})
	if _, err := p.Write(append(greet, '\n')); err != nil {
		return
	}
	f, err := os.Open(h.file.Name())
	if err != nil {
		fmt.Fprintln(os.Stderr, "holder: reading the log:", err)
		return
	}
	defer f.Close()
	for {
		h.mu.Lock()
		for h.size <= from && h.cur == p && !p.gone && !h.done {
			h.more.Wait()
		}
		size, mine, done, tail := h.size, h.cur == p && !p.gone, h.done, h.tail
		h.mu.Unlock()
		if !mine {
			return
		}
		if size > from {
			n, err := io.Copy(p, io.NewSectionReader(f, from, size-from))
			from += n
			if err != nil {
				return
			}
		}
		if done && from >= size {
			_, _ = p.Write(tail)
			return
		}
	}
}
