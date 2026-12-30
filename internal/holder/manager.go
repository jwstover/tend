package holder

// Starting holders, finding them again, and ending them.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/jwstover/tend/internal/unit"
	"github.com/jwstover/tend/internal/wire"
)

const (
	startWait = 10 * time.Second
	// endWait is how long a holder told to stop has to do it.
	endWait    = stopGrace + 2*drainWait + time.Second
	poll       = 10 * time.Millisecond
	outputTail = 4 << 10
)

// Manager is the holders of one database.
type Manager struct {
	root      string // <database>.holders
	socketDir string
	dbPath    string
	log       *slog.Logger

	// command starts the holder of dir. It is replaced by tests.
	command func(dir string) (*exec.Cmd, error)
}

// NewManager is the holders of the database at dbPath. A nil logger is the
// default one.
func NewManager(dbPath string, log *slog.Logger) (*Manager, error) {
	paths, err := wire.PathsFor(dbPath)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	// The sockets go beside the daemon's: a socket path is limited to
	// about 100 bytes.
	return &Manager{root: paths.DB + ".holders", socketDir: paths.Dir, dbPath: paths.DB,
		log: log, command: holdCommand}, nil
}

func holdCommand(dir string) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// A replaced binary reads as "<path> (deleted)" on Linux; the new one
	// is at the path.
	return exec.Command(strings.TrimSuffix(exe, " (deleted)"), "hold", dir), nil
}

// Request is what a holder is started for.
type Request struct {
	// DeviceID and RequestID are the request that asked for the session.
	// The holder is named after them.
	DeviceID, RequestID string
	// Argv is the agent. Its first word is resolved on $PATH here.
	Argv []string
	Cwd  string
	// Env is the holder's and the agent's environment; nil is this
	// process's. It is not written to disk. systemd-run needs the user
	// manager's XDG_RUNTIME_DIR in it.
	Env []string
}

// Holder is one holder, running or ended.
type Holder struct {
	dir  string
	spec spec
}

// DeviceID and RequestID are the request the holder was started for.
func (h *Holder) DeviceID() string  { return h.spec.DeviceID }
func (h *Holder) RequestID() string { return h.spec.RequestID }

func name(device, request string) string {
	sum := sha256.Sum256([]byte(device + "\x00" + request))
	return hex.EncodeToString(sum[:12])
}

// Outcome says whether a holder was started for a request.
type Outcome int

// The outcomes. The zero value is the safe one.
const (
	Unknown Outcome = iota
	Created
	NotCreated
)

// Lookup finds the holder of a request. NotCreated is a promise: nothing
// was started, and a holder still on its way will refuse to run.
func (m *Manager) Lookup(device, request string) (*Holder, Outcome) {
	dir := filepath.Join(m.root, name(device, request))
	outcome := settle(dir, startWait)
	if outcome != Created {
		return nil, outcome
	}
	h, err := load(dir)
	if err != nil {
		return nil, Unknown
	}
	return h, Created
}

// settle decides whether dir's holder exists. A directory with no log and
// nobody holding its lock never got that far, and is removed: a holder that
// arrives later finds no directory to run in.
func settle(dir string, wait time.Duration) Outcome {
	for deadline := time.Now().Add(wait); ; time.Sleep(poll) {
		if exists(inDir(dir, logFile)) {
			return Created
		}
		f, err := os.OpenFile(inDir(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
		if errors.Is(err, fs.ErrNotExist) {
			return NotCreated
		}
		if err != nil {
			return Unknown
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			// Looked at again: the holder may have come and gone.
			outcome := Created
			if !exists(inDir(dir, logFile)) {
				outcome = NotCreated
				if os.RemoveAll(dir) != nil {
					outcome = Unknown
				}
			}
			f.Close()
			return outcome
		}
		f.Close()
		if time.Now().After(deadline) {
			return Unknown // one is starting, and does not get on
		}
	}
}

func load(dir string) (*Holder, error) {
	h := &Holder{dir: dir}
	if err := readJSON(inDir(dir, specFile), &h.spec); err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	return h, nil
}

// Start starts the holder of a request, outside this process's own unit so
// that it outlives it. A request that has its holder already gets that one.
// An agent that cannot be run still makes a holder, whose log ends saying
// why.
func (m *Manager) Start(ctx context.Context, req Request) (*Holder, error) {
	if req.RequestID == "" || len(req.Argv) == 0 {
		return nil, errors.New("a holder needs a request id and a command")
	}
	switch h, outcome := m.Lookup(req.DeviceID, req.RequestID); outcome {
	case Created:
		return h, nil
	case Unknown:
		return nil, fmt.Errorf("cannot tell whether request %s has a holder already", req.RequestID)
	}
	// An absolute path, as a holder may get another PATH. A version
	// manager's shim is not seen through: the caller names the real
	// binary.
	path, err := exec.LookPath(req.Argv[0])
	if err != nil {
		return nil, fmt.Errorf("finding the agent: %w", err)
	}
	if path, err = filepath.Abs(path); err != nil {
		return nil, err
	}

	id := name(req.DeviceID, req.RequestID)
	sum := sha256.Sum256([]byte(m.dbPath + "\x00" + id))
	h := &Holder{dir: filepath.Join(m.root, id), spec: spec{
		Protocol: ProtocolVersion, DeviceID: req.DeviceID, RequestID: req.RequestID,
		Argv: append([]string{path}, req.Argv[1:]...), Cwd: req.Cwd,
		Socket:    filepath.Join(m.socketDir, "h-"+hex.EncodeToString(sum[:8])+".sock"),
		CreatedAt: time.Now().UTC(),
	}}
	if unit.Available() {
		h.spec.Unit = "tend-hold-" + unit.Key(m.dbPath) + "-" + id + ".scope"
	} else if runtime.GOOS != "darwin" { // there, a new session is enough
		m.log.Warn("no systemd: the agent's holder is a plain detached process, and may be stopped with the daemon",
			"request_id", req.RequestID)
	}

	if err := wire.EnsureDir(m.root); err != nil {
		return nil, err
	}
	if err := os.Mkdir(h.dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the holder's directory: %w", err)
	}
	if err := m.spawn(ctx, h, req.Env); err != nil {
		// What got as far as a log is a holder, to be read and removed.
		if settle(h.dir, 0) == Created {
			return h, nil
		}
		return nil, fmt.Errorf("starting the holder: %w", err)
	}
	return h, nil
}

func (m *Manager) spawn(ctx context.Context, h *Holder, env []string) error {
	if err := writeJSON(inDir(h.dir, specFile), h.spec); err != nil {
		return err
	}
	output, err := os.OpenFile(inDir(h.dir, outputFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer output.Close()
	cmd, err := m.command(h.dir)
	if err != nil {
		return err
	}
	if env != nil {
		cmd.Env = append(env, cmd.Env...)
	}
	cmd.Dir = h.dir
	cmd.Stdout, cmd.Stderr = output, output
	// Its own session, which is all macOS needs.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if h.spec.Unit != "" {
		if cmd, err = unit.Wrap(cmd, h.spec.Unit); err != nil {
			return err
		}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	timeout := time.After(startWait)
	for {
		if c, err := net.Dial("unix", h.spec.Socket); err == nil {
			c.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			_ = cmd.Process.Kill()
			<-exited //nolint:errcheck // only waits for it to end
			return errors.New("it did not come up")
		case err := <-exited:
			if exists(inDir(h.dir, logFile)) {
				return nil // it ran and is over already
			}
			said, _ := os.ReadFile(inDir(h.dir, outputFile))
			said = said[max(0, len(said)-outputTail):]
			return fmt.Errorf("it exited (%v): %s", err, strings.TrimSpace(string(said)))
		case <-time.After(poll):
		}
	}
}

// Find lists the holders that have run, or are running, and have not been
// removed. An ended one still has its log, to be read to the end and then
// removed.
func (m *Manager) Find() ([]*Holder, error) {
	entries, err := os.ReadDir(m.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Holder
	for _, e := range entries {
		dir := filepath.Join(m.root, e.Name())
		if !exists(inDir(dir, logFile)) {
			continue
		}
		h, err := load(dir)
		if err != nil {
			m.log.Warn("unreadable holder", "dir", dir, "err", err)
			continue
		}
		out = append(out, h)
	}
	return out, nil
}

// Recover is Find for a daemon that has just started: it also clears up
// after holders that never started, and stops what a holder that died left
// running. No Start may run meanwhile. The stopping goes on after it has
// returned, until ctx ends: it can take seconds a holder, and a daemon's
// clients do not wait that long for it to come up.
func (m *Manager) Recover(ctx context.Context) ([]*Holder, error) {
	entries, err := os.ReadDir(m.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		// One still starting is left alone.
		settle(filepath.Join(m.root, e.Name()), 0)
	}
	holders, err := m.Find()
	var dead []*Holder
	for _, h := range holders {
		if h.Alive() {
			m.log.Info("found a holder", "request_id", h.RequestID())
		} else {
			dead = append(dead, h)
		}
	}
	go func() {
		for _, h := range dead {
			if ctx.Err() != nil {
				return
			}
			// One removed meanwhile has nothing left to stop.
			if err := h.Stop(ctx); err != nil && exists(h.dir) {
				m.log.Error("clearing up after a holder", "request_id", h.RequestID(), "err", err)
			}
		}
	}()
	return holders, err
}

// Alive reports whether the holder's process is running.
func (h *Holder) Alive() bool {
	f, err := os.Open(inDir(h.dir, lockFile))
	if err != nil {
		return false
	}
	defer f.Close() // which unlocks
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// LogSize is how much has been logged so far.
func (h *Holder) LogSize() (int64, error) {
	info, err := os.Stat(inDir(h.dir, logFile))
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Stderr is where the agent's recent stderr is, for saying why it failed.
func (h *Holder) Stderr() string { return inDir(h.dir, stderrFile) }

// Stop ends the session and returns once the holder and everything it
// started has gone. The log stays.
func (h *Holder) Stop(ctx context.Context) error {
	var p pids
	if err := readJSON(inDir(h.dir, pidFile), &p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if h.Alive() && is(p.PID, p.Start) {
		_ = syscall.Kill(p.PID, syscall.SIGTERM)
		if !h.gone(ctx, endWait) {
			// It is stuck. Its processes are listed while it still holds
			// them together.
			procs := descendants(processes(), p.PID)
			signalAll(procs, syscall.SIGKILL)
			if is(p.PID, p.Start) {
				_ = syscall.Kill(p.PID, syscall.SIGKILL)
			}
		}
	}
	// A holder that was killed leaves its agent to notice its closed
	// stdin, which it may not. Only a process known to be the agent is
	// signalled: its pid may be anyone's by now.
	if !h.Alive() && is(p.AgentPID, p.AgentStart) {
		procs := descendants(processes(), p.AgentPID)
		_ = syscall.Kill(-p.AgentPID, syscall.SIGKILL)
		_ = syscall.Kill(p.AgentPID, syscall.SIGKILL)
		signalAll(procs, syscall.SIGKILL)
	}
	// The scope has whatever else is left.
	if h.spec.Unit != "" && unit.Active(h.spec.Unit) {
		if err := unit.Stop(ctx, h.spec.Unit); err != nil {
			return fmt.Errorf("stopping %s: %w", h.spec.Unit, err)
		}
	}
	if !h.gone(ctx, endWait) {
		return fmt.Errorf("the holder of request %s did not stop", h.spec.RequestID)
	}
	return nil
}

func (h *Holder) gone(ctx context.Context, wait time.Duration) bool {
	for deadline := time.Now().Add(wait); h.Alive(); time.Sleep(poll) {
		if ctx.Err() != nil || time.Now().After(deadline) {
			return false
		}
	}
	return true
}

// Remove stops the holder and deletes its log and everything else of it.
// Call it once the session has ended and its transcript is saved.
func (h *Holder) Remove(ctx context.Context) error {
	if err := h.Stop(ctx); err != nil {
		return err
	}
	_ = os.Remove(h.spec.Socket)
	return os.RemoveAll(h.dir)
}
