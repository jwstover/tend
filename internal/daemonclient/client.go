// Package daemonclient is the one client of tend's daemon, shared by the TUI
// and the CLI. It connects to the database's socket, starts the daemon when
// there is none, asks an older one to make way, and reconnects.
package daemonclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/unit"
	"github.com/jwstover/tend/internal/wire"
)

var (
	// ErrNotRunning is returned, with Options.NoStart, when no daemon
	// serves the database.
	ErrNotRunning = errors.New("the tend daemon is not running")
	// ErrDisconnected is a call or a stream cut off with its connection. A
	// call may or may not have happened.
	ErrDisconnected = errors.New("the connection to the tend daemon was lost")
	// ErrClosed is a call on a closed Client.
	ErrClosed = errors.New("the daemon client is closed")
)

// Options configures a Client. DBPath and Version are required.
type Options struct {
	DBPath  string
	Version string // this program's, for hello and for restarting an older daemon
	// APIVersions defaults to api.Version alone.
	APIVersions []int
	// NoStart only connects to a daemon already running, and leaves it as
	// it is.
	NoStart bool
	// Command starts a daemon for the database. The default runs this
	// executable's `daemon` command.
	Command func(dbPath string) (*exec.Cmd, error)
	// SilenceLimit is how long a subscription waits without a frame before
	// reconnecting; three heartbeats by default.
	SilenceLimit time.Duration

	// scoped puts a started daemon in a systemd scope of its own.
	scoped bool
}

const (
	startWait   = 10 * time.Second
	stopWait    = 10 * time.Second
	helloWait   = 10 * time.Second
	dialRetry   = 20 * time.Millisecond
	maxLogBytes = 5 << 20
)

// Client talks to one database's daemon. It reconnects as needed: a call
// after a lost connection dials again, and subscriptions and followed
// streams carry on by themselves. It is safe for concurrent use.
type Client struct {
	opts  Options
	paths wire.Paths

	mu     sync.Mutex // held while connecting
	link   *link      // the connection calls and streams share
	links  map[*link]struct{}
	closed bool
}

// Dial connects to the daemon of opts.DBPath, starting one if there is none.
func Dial(ctx context.Context, opts Options) (*Client, error) {
	if len(opts.APIVersions) == 0 {
		opts.APIVersions = []int{api.Version}
	}
	if opts.Command == nil {
		opts.Command, opts.scoped = daemonCommand, true
	}
	if opts.SilenceLimit <= 0 {
		opts.SilenceLimit = 3 * api.HeartbeatSeconds * time.Second
	}
	if !opts.NoStart {
		// The database's directory has to exist for its path to resolve
		// the same way before and after the daemon creates the file.
		if err := os.MkdirAll(filepath.Dir(opts.DBPath), 0o755); err != nil {
			return nil, fmt.Errorf("creating db directory: %w", err)
		}
	}
	paths, err := wire.PathsFor(opts.DBPath)
	if err != nil {
		return nil, err
	}
	c := &Client{opts: opts, paths: paths, links: map[*link]struct{}{}}
	if _, err := c.shared(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// Close drops every connection. The daemon keeps running.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for l := range c.links {
		l.fail(ErrClosed)
	}
	c.links = map[*link]struct{}{}
	return nil
}

// Hello is what the daemon answered on the current connection.
func (c *Client) Hello(ctx context.Context) (api.HelloResult, error) {
	l, err := c.shared(ctx)
	if err != nil {
		return api.HelloResult{}, err
	}
	return l.hello, nil
}

// Call calls a method and decodes its result into result, which may be nil.
// A call cut off by a lost connection fails with ErrDisconnected and is not
// sent again. A refusal is a *wire.Error.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	l, err := c.shared(ctx)
	if err != nil {
		return err
	}
	return l.call(ctx, method, params, result)
}

// Status describes the running daemon.
func (c *Client) Status(ctx context.Context) (api.DaemonStatusResult, error) {
	var res api.DaemonStatusResult
	err := c.Call(ctx, api.MethodDaemonStatus, api.Empty{}, &res)
	return res, err
}

// Stop stops the daemon and returns once it has let go of the connection.
func (c *Client) Stop(ctx context.Context) error {
	l, err := c.shared(ctx)
	if err != nil {
		return err
	}
	return l.shutDown(ctx, api.MethodDaemonStop)
}

// Restart replaces the daemon with a new one started from this program.
func (c *Client) Restart(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	l := c.link
	if l == nil || l.dead() {
		var err error
		if l, err = c.connectLocked(ctx); err != nil {
			return err
		}
	}
	if err := l.shutDown(ctx, api.MethodDaemonRestart); err != nil {
		return err
	}
	_, err := c.connectLocked(ctx)
	return err
}

// shared returns the connection calls and streams use, making one if needed.
func (c *Client) shared(ctx context.Context) (*link, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	if c.link != nil && !c.link.dead() {
		return c.link, nil
	}
	return c.connectLocked(ctx)
}

func (c *Client) connectLocked(ctx context.Context) (*link, error) {
	l, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	delete(c.links, c.link)
	c.link = l
	c.links[l] = struct{}{}
	return l, nil
}

// connect dials, starts a daemon when there is none, says hello, and
// replaces a daemon older than this program.
func (c *Client) connect(ctx context.Context) (*link, error) {
	// More than one restart happens only while an older program keeps
	// starting its own daemon first.
	// drops counts the hellos cut off in a row by a daemon on its way out,
	// which must not use up the restarts.
	for restarts, drops := 0, 0; ; {
		nc, err := wire.Dial(c.paths)
		if err != nil {
			if !wire.NoDaemon(err) {
				return nil, fmt.Errorf("connecting to the tend daemon: %w", err)
			}
			if c.opts.NoStart {
				return nil, ErrNotRunning
			}
			if nc, err = c.start(ctx); err != nil {
				return nil, err
			}
		}
		l := newLink(nc)
		err = l.sayHello(ctx, c.opts)
		var daemonVersion string
		var daemonAPIs []int
		var refused *wire.Error
		switch {
		case err == nil:
			daemonVersion, daemonAPIs = l.hello.DaemonVersion, []int{l.hello.APIVersion}
		case errors.As(err, &refused) && refused.Kind() == api.ErrUnsupported:
			daemonVersion, daemonAPIs = refused.Data.DaemonVersion, refused.Data.APIVersions
		case errors.Is(err, ErrDisconnected) && drops < 3 && ctx.Err() == nil:
			drops++
			continue
		default:
			l.fail(ErrClosed)
			return nil, err
		}
		drops = 0
		if !c.opts.NoStart && restarts < 3 &&
			shouldRestart(c.opts.Version, c.opts.APIVersions, daemonVersion, daemonAPIs) {
			// Another client may have asked first; either way it goes.
			if serr := l.shutDown(ctx, api.MethodDaemonRestart); serr != nil && !errors.Is(serr, ErrDisconnected) {
				l.fail(ErrClosed)
				return nil, fmt.Errorf("restarting the older tend daemon: %w", serr)
			}
			restarts++
			continue
		}
		if err != nil {
			l.fail(ErrClosed)
			return nil, err
		}
		return l, nil
	}
}

// start runs a daemon and dials it. Several clients may do this at once:
// the lock file lets one daemon through, the others exit, and everyone ends
// up connected to the one.
func (c *Client) start(ctx context.Context) (*net.UnixConn, error) {
	cmd, err := c.opts.Command(c.paths.DB)
	if err != nil {
		return nil, fmt.Errorf("starting the tend daemon: %w", err)
	}
	log, err := openLog(c.paths.Log)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	// Not this program's working directory, which the daemon would pin: it
	// may be a worktree that is later removed.
	cmd.Dir = filepath.Dir(c.paths.DB)
	// Its own session, so it outlives this program and its terminal. The
	// log takes its output, a panic's trace included.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Its own scope as well: a `tend` run by a workflow step would
	// otherwise start a daemon inside that step's scope, to be stopped
	// with it.
	if c.opts.scoped && unit.Available() {
		if cmd, err = unit.Wrap(cmd, unit.Name("daemon-"+unit.Key(c.paths.DB))); err != nil {
			return nil, fmt.Errorf("starting the tend daemon: %w", err)
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the tend daemon: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	timeout := time.After(startWait)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout:
			return nil, fmt.Errorf("the tend daemon did not come up; see %s", c.paths.Log)
		case err := <-exited:
			if err != nil {
				return nil, fmt.Errorf("the tend daemon failed to start (%w); see %s", err, c.paths.Log)
			}
			exited = nil // another daemon has the database; wait for it
		case <-time.After(dialRetry):
		}
		nc, err := wire.Dial(c.paths)
		if err == nil {
			return nc, nil
		}
		if !wire.NoDaemon(err) {
			return nil, fmt.Errorf("connecting to the tend daemon: %w", err)
		}
	}
}

// openLog opens the daemon's log for appending, keeping one old copy once
// it has grown large.
func openLog(path string) (*os.File, error) {
	if info, err := os.Stat(path); err == nil && info.Size() > maxLogBytes {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening the daemon log: %w", err)
	}
	return f, nil
}

func daemonCommand(dbPath string) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// A replaced binary reads as "<path> (deleted)" on Linux; the new one
	// is at the path.
	exe = strings.TrimSuffix(exe, " (deleted)")
	return exec.Command(exe, "--db", dbPath, "daemon"), nil
}

// NewRequestID makes the request_id of a change. A caller keeps it to send
// the same change again after ErrDisconnected, and gets the first result.
func NewRequestID() api.RequestID {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	return api.RequestID(hex.EncodeToString(b[:]))
}

// link is one connection. Its reader goroutine never waits on whoever uses
// what it reads: responses and events are queued, and a stream holds at
// most the credit it granted.
type link struct {
	nc    *net.UnixConn
	hello api.HelloResult
	gone  chan struct{} // closed once the connection is over

	wmu sync.Mutex

	mu      sync.Mutex
	err     error
	nextID  int
	pending map[string]chan wire.Message
	streams map[uint32]*Stream
	sub     *Subscription
}

func newLink(nc *net.UnixConn) *link {
	l := &link{nc: nc, gone: make(chan struct{}), pending: map[string]chan wire.Message{}, streams: map[uint32]*Stream{}}
	go l.read()
	return l
}

func (l *link) dead() bool {
	select {
	case <-l.gone:
		return true
	default:
		return false
	}
}

// fail ends the connection; err is what its streams then report.
func (l *link) fail(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return
	}
	l.err = err
	l.nc.Close()
	close(l.gone)
	for _, s := range l.streams {
		s.finish(err)
	}
	l.streams = map[uint32]*Stream{}
}

func (l *link) sayHello(ctx context.Context, opts Options) error {
	ctx, cancel := context.WithTimeout(ctx, helloWait)
	defer cancel()
	return l.call(ctx, api.MethodHello, api.HelloParams{
		ClientVersion: opts.Version, APIVersions: opts.APIVersions,
	}, &l.hello)
}

// shutDown asks the daemon to stop or restart and waits for it to hang up.
func (l *link) shutDown(ctx context.Context, method string) error {
	if err := l.call(ctx, method, api.DaemonControlParams{RequestID: NewRequestID()}, nil); err != nil &&
		!errors.Is(err, ErrDisconnected) {
		return err
	}
	select {
	case <-l.gone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(stopWait):
		return errors.New("the tend daemon did not stop")
	}
}

// send writes one message. With an id it expects an answer on the channel
// returned.
func (l *link) send(method string, params any, wantReply bool) (chan wire.Message, string, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, "", fmt.Errorf("encoding %s: %w", method, err)
	}
	m := wire.Message{JSONRPC: "2.0", Method: method, Params: raw}
	var reply chan wire.Message
	var id string
	if wantReply {
		reply = make(chan wire.Message, 1)
		l.mu.Lock()
		l.nextID++
		id = fmt.Sprint(l.nextID)
		l.pending[id] = reply
		l.mu.Unlock()
		m.ID = json.RawMessage(id)
	}
	body, err := json.Marshal(m)
	if err != nil {
		return nil, "", fmt.Errorf("encoding %s: %w", method, err)
	}
	l.wmu.Lock()
	defer l.wmu.Unlock()
	err = l.nc.SetWriteDeadline(time.Now().Add(helloWait))
	if err == nil {
		err = wire.WriteFrame(l.nc, api.FrameJSON, body)
	}
	if err != nil {
		l.fail(ErrDisconnected)
		return nil, "", ErrDisconnected
	}
	return reply, id, nil
}

func (l *link) call(ctx context.Context, method string, params, result any) error {
	reply, id, err := l.send(method, params, true)
	if err != nil {
		return err
	}
	defer func() {
		l.mu.Lock()
		delete(l.pending, id)
		l.mu.Unlock()
	}()
	var m wire.Message
	select {
	case m = <-reply:
	case <-ctx.Done():
		return ctx.Err()
	case <-l.gone:
		select { // the answer may have arrived just before the end
		case m = <-reply:
		default:
			return ErrDisconnected
		}
	}
	if m.Error != nil {
		return m.Error
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(m.Result, result); err != nil {
		return fmt.Errorf("decoding the result of %s: %w", method, err)
	}
	return nil
}

func (l *link) read() {
	defer l.fail(ErrDisconnected)
	for {
		l.mu.Lock()
		sub := l.sub
		l.mu.Unlock()
		if sub != nil {
			if err := l.nc.SetReadDeadline(time.Now().Add(sub.silence)); err != nil {
				return
			}
		}
		typ, body, err := wire.ReadFrame(l.nc)
		if err != nil {
			return
		}
		switch typ {
		case api.FrameStream:
			id, data, err := wire.ParseStreamBody(body)
			if err != nil {
				return
			}
			l.mu.Lock()
			s := l.streams[id]
			if len(data) == 0 {
				delete(l.streams, id)
			}
			l.mu.Unlock()
			if s == nil {
				continue // closed here already
			}
			if len(data) == 0 {
				s.finish(io.EOF)
			} else {
				s.add(data)
			}
		case api.FrameJSON:
			var m wire.Message
			if err := json.Unmarshal(body, &m); err != nil {
				return
			}
			if m.Method != "" {
				// Read again: it may have been set during the read.
				if sub := l.subscription(); sub != nil {
					sub.receive(l, m.Method, m.Params)
				}
				continue
			}
			l.mu.Lock()
			reply := l.pending[string(m.ID)]
			delete(l.pending, string(m.ID))
			l.mu.Unlock()
			if reply != nil {
				reply <- m
			}
		}
	}
}

func (l *link) subscription() *Subscription {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sub
}

// sharesNone reports whether two version lists have nothing in common.
func sharesNone(a, b []int) bool {
	return !slices.ContainsFunc(a, func(v int) bool { return slices.Contains(b, v) })
}
