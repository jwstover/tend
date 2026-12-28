// Package daemon is tend's node daemon: one process per database that
// serves the local API (internal/api) on a Unix socket. It answers hello
// and the daemon.* methods, sends events, serves streams, notices other
// programs' writes to the database, and saves every change asked of it
// before acting (requests.go). The work it hosts (workflow runs,
// internal/runhost) is handed to it in Options.
package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/wire"
)

// ChangeWatcher says whether another connection has committed to the
// database since the last call. *store.Watcher is the one used.
type ChangeWatcher interface {
	Changed(ctx context.Context) (bool, error)
}

// Database is the daemon's hold on the database.
type Database struct {
	Changes  ChangeWatcher
	Requests Requests
	// Close may be nil.
	Close func() error
}

// Handler answers one method that changes nothing; an Action carries out
// one that does. An error that is a *wire.Error reaches the client as it
// is.
type Handler func(ctx context.Context, call *Call) (any, error)

// Call is one request as a Handler sees it.
type Call struct {
	Params json.RawMessage
	Caller api.Caller

	conn *conn
}

// OpenStream opens a stream of the file at path from offset. The stream
// ends at the end of the file once done reports true; a nil done means the
// file is complete already. Until then it follows the file, which need not
// exist yet. done is called often and must be cheap.
func (c *Call) OpenStream(path string, offset int64, done func() bool) (api.StreamResult, error) {
	if offset < 0 {
		return api.StreamResult{}, wire.Errorf(api.ErrInvalid, "offset %d is negative", offset)
	}
	return c.conn.openSource(&fileSource{path: path, offset: offset, done: done})
}

// OpenSource opens a stream of what src gives. The stream closes src.
func (c *Call) OpenSource(src Source) (api.StreamResult, error) {
	res, err := c.conn.openSource(src)
	if err != nil {
		_ = src.Close()
	}
	return res, err
}

// Options configures a daemon.
type Options struct {
	DBPath  string
	Version string
	// APIVersions defaults to api.Version alone.
	APIVersions []int
	// Open opens the database, once this process is known to be the only
	// daemon for it. It is required.
	Open func(ctx context.Context, dbPath string) (Database, error)
	// Snapshot fills in the live records, for events.subscribe and
	// daemon.status. Nil means nothing is live.
	Snapshot func(ctx context.Context) (api.SnapshotEvent, error)
	// Handlers answers methods beyond the daemon's own.
	Handlers map[string]Handler
	// Actions carries out the methods that change something.
	Actions map[string]Action
	// Work runs the daemon's own work until ctx ends, which is when the
	// daemon stops. It is started once the database is open and unfinished
	// requests are settled, and the database stays open until it returns.
	Work func(ctx context.Context, bus Bus)

	PollInterval time.Duration // how often the database is checked; 500ms
	Heartbeat    time.Duration // api.HeartbeatSeconds
	Logger       *slog.Logger

	// peerUID is replaced by tests: they cannot connect as another user.
	peerUID func(*net.UnixConn) (int, error)
}

const (
	lockWait = 5 * time.Second
	// followInterval is how often a stream at the end of a growing file
	// looks for more.
	followInterval = 100 * time.Millisecond
)

// Bus is what Work is given to talk to the daemon.
type Bus interface {
	// Publish sends an event to every subscriber, as server.publish does.
	Publish(name, id string, build func(seq uint64) any)
	// Changed receives after the database has been written, by the daemon
	// or anything else. Several writes may arrive as one.
	Changed() <-chan struct{}
}

type bus struct{ s *server }

func (b bus) Publish(name, id string, build func(seq uint64) any) { b.s.publish(name, id, build) }
func (b bus) Changed() <-chan struct{}                            { return b.s.changed }

func (s *server) signalChanged() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

type server struct {
	opts      Options
	paths     wire.Paths
	log       *slog.Logger
	instance  string
	startedAt time.Time
	methods   map[string]api.Access
	stop      context.CancelFunc
	ctx       context.Context // ends when the daemon stops

	requests  Requests
	actions   map[string]Action
	changes   map[string]bool // the methods that need a request_id
	recovered chan struct{}   // closed once unfinished requests are settled
	changed   chan struct{}   // the database has been written
	claimMu   sync.Mutex
	claims    map[string]chan struct{} // the requests being worked on

	mu    sync.Mutex
	conns map[*conn]struct{}
}

// Run serves the database's socket until ctx ends or a client asks it to
// stop. It returns nil without doing anything when another daemon already
// serves the database.
func Run(ctx context.Context, opts Options) error {
	if len(opts.APIVersions) == 0 {
		opts.APIVersions = []int{api.Version}
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 500 * time.Millisecond
	}
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = api.HeartbeatSeconds * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if opts.peerUID == nil {
		opts.peerUID = wire.PeerUID
	}
	if opts.Open == nil {
		return errors.New("daemon.Options.Open is required")
	}
	if err := checkActions(opts.Actions, opts.Handlers); err != nil {
		return err
	}
	// The lock lives beside the database, and the path has to resolve the
	// same way before and after the database is created.
	if err := os.MkdirAll(filepath.Dir(opts.DBPath), 0o755); err != nil {
		return fmt.Errorf("creating db directory: %w", err)
	}
	paths, err := wire.PathsFor(opts.DBPath)
	if err != nil {
		return err
	}
	if err := wire.EnsureDir(paths.Dir); err != nil {
		return err
	}
	lock, err := takeLock(ctx, paths)
	if err != nil {
		return err
	}
	if lock == nil {
		opts.Logger.Info("another daemon serves this database", "db", paths.DB)
		return nil
	}
	// Closing the file releases the lock; the file itself stays, as
	// removing a lock file lets two processes lock different ones.
	defer lock.Close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	db, err := opts.Open(ctx, paths.DB)
	if err != nil {
		return fmt.Errorf("opening the database: %w", err)
	}
	if db.Close != nil {
		defer func() { _ = db.Close() }()
	}

	s := &server{
		opts: opts, paths: paths, log: opts.Logger,
		instance: newInstanceID(), startedAt: time.Now().UTC(),
		methods: map[string]api.Access{}, stop: cancel,
		conns: map[*conn]struct{}{}, ctx: ctx,
		requests: db.Requests, changes: changingMethods(),
		actions:   map[string]Action{api.MethodDaemonStop: daemonControl, api.MethodDaemonRestart: daemonControl},
		recovered: make(chan struct{}), changed: make(chan struct{}, 1), claims: map[string]chan struct{}{},
	}
	for method, a := range opts.Actions {
		s.actions[method], s.changes[method] = a, true
	}
	for _, m := range api.Methods() {
		s.methods[m.Name] = m.Access
	}

	// Holding the lock, any socket left behind is a dead daemon's.
	if err := os.Remove(paths.Socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing the old socket: %w", err)
	}
	_ = os.Remove(paths.OtherSocket)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: paths.Socket, Net: "unix"})
	if err != nil {
		return fmt.Errorf("listening on %s: %w", paths.Socket, err)
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(paths.Socket, 0o600); err != nil {
		listener.Close()
		return fmt.Errorf("closing the socket to other users: %w", err)
	}
	socket, err := os.Lstat(paths.Socket)
	if err != nil {
		listener.Close()
		return fmt.Errorf("checking the socket: %w", err)
	}
	// ours reports whether the socket file is still the one made above.
	ours := func() bool {
		now, err := os.Lstat(paths.Socket)
		return err == nil && os.SameFile(socket, now)
	}
	s.log.Info("daemon started", "db", paths.DB, "socket", paths.Socket,
		"version", opts.Version, "instance", s.instance, "pid", os.Getpid())

	var wg sync.WaitGroup
	wg.Go(func() { s.accept(ctx, listener, &wg) })
	wg.Go(func() { s.watch(ctx, db.Changes, ours) })
	wg.Go(s.recoverRequests)
	wg.Go(s.prune)
	if opts.Work != nil {
		wg.Go(func() {
			select {
			case <-s.recovered:
				opts.Work(ctx, bus{s})
			case <-ctx.Done():
			}
		})
	}

	<-ctx.Done()
	// The socket goes first, so that a client whose connection drops finds
	// nothing to connect to and starts a new daemon.
	if ours() {
		_ = os.Remove(paths.Socket)
	}
	listener.Close()
	s.mu.Lock()
	for c := range s.conns {
		c.close()
	}
	s.mu.Unlock()
	wg.Wait()
	s.log.Info("daemon stopped", "instance", s.instance)
	return nil
}

// takeLock locks the database's lock file. It returns nil when a daemon
// that answers already holds it, and waits out one that is shutting down.
func takeLock(ctx context.Context, paths wire.Paths) (*os.File, error) {
	f, err := os.OpenFile(paths.Lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", paths.Lock, err)
	}
	deadline := time.Now().Add(lockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("locking %s: %w", paths.Lock, err)
		}
		if c, err := wire.Dial(paths); err == nil {
			c.Close()
			f.Close()
			return nil, nil
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("%s is locked by a daemon that does not answer", paths.Lock)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	// The pid is for a person looking into a stuck daemon.
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt(fmt.Appendf(nil, "%d\n", os.Getpid()), 0)
	}
	return f, nil
}

func (s *server) accept(ctx context.Context, listener *net.UnixListener, wg *sync.WaitGroup) {
	for {
		nc, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			s.log.Error("accepting a connection", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		// The socket's mode already keeps other users out; this holds even
		// if something changes it.
		if uid, err := s.opts.peerUID(nc); err != nil || uid != os.Getuid() {
			s.log.Warn("refused a connection from another user", "uid", uid, "err", err)
			nc.Close()
			continue
		}
		c := newConn(ctx, s, nc)
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			nc.Close()
			return
		}
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		wg.Go(c.read)
		wg.Go(c.write)
		wg.Go(c.tick)
	}
}

func (s *server) drop(c *conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

// watch turns other programs' writes into tasks.changed, and stops the
// daemon if its socket is taken away (a cleared runtime directory), since
// nothing could reach it and the next client starts another.
func (s *server) watch(ctx context.Context, watcher ChangeWatcher, ours func() bool) {
	tick := time.NewTicker(s.opts.PollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !ours() {
			s.log.Warn("the socket is gone, stopping", "socket", s.paths.Socket)
			s.stop()
			return
		}
		if watcher == nil {
			continue
		}
		changed, err := watcher.Changed(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("checking the database for changes", "err", err)
			}
			continue
		}
		if changed {
			s.signalChanged()
			s.publish(api.EventTasksChanged, "", func(seq uint64) any {
				return api.TasksChangedEvent{Seq: seq}
			})
		}
	}
}

// publish sends an event to every subscriber. It never waits for one: an
// event still unsent for the same name and record id is replaced by this
// one, which carries the whole record. build is given the seq the event
// gets on a connection.
func (s *server) publish(name, id string, build func(seq uint64) any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		c.publish(name, id, build)
	}
}

func (s *server) snapshot(ctx context.Context) (api.SnapshotEvent, error) {
	var snap api.SnapshotEvent
	if s.opts.Snapshot != nil {
		var err error
		if snap, err = s.opts.Snapshot(ctx); err != nil {
			return snap, err
		}
	}
	// Required lists are sent as [], never null.
	if snap.Sessions == nil {
		snap.Sessions = []api.Session{}
	}
	if snap.Runs == nil {
		snap.Runs = []api.Run{}
	}
	if snap.Approvals == nil {
		snap.Approvals = []api.Approval{}
	}
	return snap, nil
}

// handle answers one request. It is the one place a method's access is
// checked, before anything runs. then, when set, runs after the response is
// written.
func (s *server) handle(c *conn, m wire.Message) (result any, then func(), err error) {
	if m.Method == api.MethodHello {
		result, err = s.hello(c, m.Params)
		return result, nil, err
	}
	if !c.greeted {
		return nil, nil, wire.Errorf(api.ErrInvalid, "hello must be the first call")
	}
	// A client with no API version in common may still ask the daemon to
	// make way for a newer one.
	if !c.compatible && m.Method != api.MethodDaemonRestart && m.Method != api.MethodDaemonStop {
		return nil, nil, wire.Errorf(api.ErrUnsupported, "no API version in common")
	}
	access, known := s.methods[m.Method]
	handler := s.opts.Handlers[m.Method]
	if !known {
		if handler == nil && !s.changes[m.Method] {
			return nil, nil, &wire.Error{Code: wire.CodeMethodNotFound, Message: "unknown method " + m.Method}
		}
		access = api.AccessLocal
	}
	if access != api.AccessOpen && c.caller != api.CallerLocal {
		return nil, nil, wire.Errorf(api.ErrNotAllowed, "%s can only be called at the machine", m.Method)
	}

	if s.changes[m.Method] {
		result, fresh, err := s.change(c, m.Method, m.Params)
		// Both only stop: the client that asked for a restart starts the
		// new daemon, from its own executable. A repeat stops nothing.
		if err == nil && fresh && isDaemonControl(m.Method) {
			s.log.Info("asked to stop", "method", m.Method)
			then = s.stop
		}
		return result, then, err
	}

	switch m.Method {
	case api.MethodDaemonStatus:
		snap, err := s.snapshot(c.ctx)
		if err != nil {
			return nil, nil, err
		}
		return api.DaemonStatusResult{
			DaemonVersion: s.opts.Version, APIVersions: s.opts.APIVersions,
			InstanceID: s.instance, StartedAt: s.startedAt, LiveRuns: len(snap.Runs),
		}, nil, nil
	case api.MethodEventsSubscribe:
		c.hold()
		return api.Empty{}, func() {
			snap, err := s.snapshot(c.ctx)
			if err != nil {
				s.log.Error("building a snapshot", "err", err)
				c.close()
				return
			}
			c.sendSnapshot(snap)
		}, nil
	case api.MethodStreamCredit:
		var p api.StreamCreditParams
		if err := params(m.Params, &p); err != nil {
			return nil, nil, err
		}
		if p.Bytes <= 0 {
			return nil, nil, wire.Errorf(api.ErrInvalid, "credit must be more than zero")
		}
		c.credit(p.Stream, p.Bytes)
		return api.Empty{}, nil, nil
	case api.MethodStreamClose:
		var p api.StreamCloseParams
		if err := params(m.Params, &p); err != nil {
			return nil, nil, err
		}
		c.closeStream(p.Stream)
		return api.Empty{}, nil, nil
	}
	if handler == nil {
		return nil, nil, wire.Errorf(api.ErrUnsupported, "this daemon does not do %s yet", m.Method)
	}
	result, err = handler(c.ctx, &Call{Params: m.Params, Caller: c.caller, conn: c})
	return result, nil, err
}

func (s *server) hello(c *conn, raw json.RawMessage) (any, error) {
	var p api.HelloParams
	if err := params(raw, &p); err != nil {
		return nil, err
	}
	c.greeted = true
	version := 0
	for _, v := range p.APIVersions {
		if v > version && slices.Contains(s.opts.APIVersions, v) {
			version = v
		}
	}
	c.compatible = version != 0
	if !c.compatible {
		err := wire.Errorf(api.ErrUnsupported,
			"no API version in common: the daemon (tend %s) speaks %v, this client (tend %s) speaks %v; update tend",
			s.opts.Version, s.opts.APIVersions, p.ClientVersion, p.APIVersions)
		err.Data.DaemonVersion = s.opts.Version
		err.Data.APIVersions = s.opts.APIVersions
		return nil, err
	}
	return api.HelloResult{
		DaemonVersion: s.opts.Version, APIVersion: version,
		InstanceID: s.instance, Caller: c.caller,
	}, nil
}

func params(raw json.RawMessage, into any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return &wire.Error{Code: wire.CodeInvalidParams, Message: "bad parameters: " + err.Error()}
	}
	return nil
}

func newInstanceID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}
