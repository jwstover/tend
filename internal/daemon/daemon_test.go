package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/wire"
)

// The tests that need a daemon run it as a real process: this test binary,
// started again with envDB set.
const (
	envDB      = "TEND_TEST_DAEMON_DB"
	envVersion = "TEND_TEST_DAEMON_VERSION"
	envRunUser = "TEND_TEST_DAEMON_RUN_USER"
	methodFile = "test.file"
	testBeat   = 100 * time.Millisecond
)

type fileParams struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
	// Until, when set, follows the file until that path exists.
	Until string `json:"until,omitempty"`
}

func testOptions(dbPath, version string) Options {
	return Options{
		DBPath: dbPath, Version: version,
		PollInterval: 20 * time.Millisecond, Heartbeat: testBeat,
		Actions: testActions(dbPath),
		Open: func(ctx context.Context, dbPath string) (Database, error) {
			s, err := store.Open(ctx, dbPath)
			if err != nil {
				return Database{}, err
			}
			w, err := s.Watch(ctx)
			if err != nil {
				return Database{}, err
			}
			return Database{
				Changes: w, Requests: crashingRequests{s},
				Close: func() error { return errors.Join(w.Close(), s.Close()) },
			}, nil
		},
		Handlers: map[string]Handler{methodFile: func(_ context.Context, call *Call) (any, error) {
			var p fileParams
			if err := json.Unmarshal(call.Params, &p); err != nil {
				return nil, err
			}
			var done func() bool
			if p.Until != "" {
				done = func() bool { _, err := os.Stat(p.Until); return err == nil }
			}
			return call.OpenStream(p.Path, p.Offset, done)
		}},
	}
}

func TestMain(m *testing.M) {
	if db := os.Getenv(envDB); db != "" {
		wire.RunUserDir = os.Getenv(envRunUser)
		if err := Run(context.Background(), testOptions(db, os.Getenv(envVersion))); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// env is one database with the daemons started for it.
type env struct {
	t     *testing.T
	db    string
	paths wire.Paths

	mu   sync.Mutex
	pids []int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db := filepath.Join(t.TempDir(), "tend.db")
	paths, err := wire.PathsFor(db)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, db: db, paths: paths}
	t.Cleanup(func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, pid := range e.pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		for _, pid := range e.pids {
			for range 500 {
				if syscall.Kill(pid, 0) != nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		os.Remove(paths.Socket)
		os.Remove(paths.OtherSocket)
	})
	return e
}

func (e *env) options(version string) daemonclient.Options {
	return daemonclient.Options{
		DBPath: e.db, Version: version, SilenceLimit: 10 * testBeat,
		Command: func(db string) (*exec.Cmd, error) {
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), envDB+"="+db, envVersion+"="+version, envRunUser+"="+wire.RunUserDir)
			// The pid is only known once started, so it is read back from
			// cmd at cleanup time.
			e.t.Cleanup(func() {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
			})
			return cmd, nil
		},
	}
}

func (e *env) dial(version string) *daemonclient.Client {
	e.t.Helper()
	return e.dialWith(e.options(version))
}

func (e *env) dialWith(opts daemonclient.Options) *daemonclient.Client {
	e.t.Helper()
	c, err := daemonclient.Dial(e.t.Context(), opts)
	if err != nil {
		e.t.Fatalf("dial: %v\n%s", err, e.log())
	}
	e.t.Cleanup(func() { c.Close() })
	e.track(e.pid())
	return c
}

func (e *env) track(pid int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pids = append(e.pids, pid)
}

// pid is the serving daemon's, from its lock file.
func (e *env) pid() int {
	e.t.Helper()
	data, err := os.ReadFile(e.paths.Lock)
	if err != nil {
		e.t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		e.t.Fatal(err)
	}
	return pid
}

func (e *env) kill() {
	e.t.Helper()
	pid := e.pid()
	e.track(pid)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) log() string {
	data, _ := os.ReadFile(e.paths.Log)
	return string(data)
}

// write commits something from another connection, as `tend add` would.
func (e *env) write() {
	e.t.Helper()
	s, err := store.Open(e.t.Context(), e.db)
	if err != nil {
		e.t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.AddTask(e.t.Context(), "written elsewhere"); err != nil {
		e.t.Fatal(err)
	}
}

// next waits for an event of type T, passing over others.
func next[T any](t *testing.T, sub *daemonclient.Subscription) (T, daemonclient.Event) {
	t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatalf("subscription ended: %v", sub.Err())
			}
			if p, ok := ev.Payload.(T); ok {
				return p, ev
			}
		case <-timeout:
			var zero T
			t.Fatalf("no %T event", zero)
		}
	}
}

func instance(t *testing.T, c *daemonclient.Client) string {
	t.Helper()
	st, err := c.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return st.InstanceID
}

func TestClientsStartingAtOnceShareOneDaemon(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var started []*exec.Cmd
	opts := e.options("v1.0.0")
	command := opts.Command
	opts.Command = func(db string) (*exec.Cmd, error) {
		cmd, err := command(db)
		mu.Lock()
		started = append(started, cmd)
		mu.Unlock()
		return cmd, err
	}
	clients := make([]*daemonclient.Client, 8)
	var wg sync.WaitGroup
	for i := range clients {
		wg.Go(func() {
			c, err := daemonclient.Dial(t.Context(), opts)
			if err != nil {
				t.Errorf("dial: %v", err)
				return
			}
			clients[i] = c
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	e.track(e.pid())
	want := instance(t, clients[0])
	for _, c := range clients {
		defer c.Close()
		if got := instance(t, c); got != want {
			t.Errorf("instance %s, want %s", got, want)
		}
	}
	// The daemons that lost the race exit.
	var alive int
	for range 500 {
		alive = 0
		mu.Lock()
		for _, cmd := range started {
			if cmd.Process != nil && syscall.Kill(cmd.Process.Pid, 0) == nil {
				alive++
			}
		}
		mu.Unlock()
		if alive == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("%d daemons left running, want 1", alive)
}

func TestEachDatabaseHasItsOwnDaemon(t *testing.T) {
	a, b := newEnv(t), newEnv(t)
	ca, cb := a.dial("v1.0.0"), b.dial("v1.0.0")
	if instance(t, ca) == instance(t, cb) || a.paths.Socket == b.paths.Socket {
		t.Error("two databases share a daemon")
	}
}

// /run/user/<uid> appears when the user logs in, so a daemon started before
// (by cron, say) listens somewhere other than where a later process looks
// first.
func TestOneDaemonAcrossSocketDirectories(t *testing.T) {
	defer func(dir string) { wire.RunUserDir = dir }(wire.RunUserDir)
	// A short name: a socket path is limited to about 100 bytes.
	runUser, err := os.MkdirTemp("", "ru")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runUser) })
	wire.RunUserDir = runUser

	e := newEnv(t)
	want := instance(t, e.dial("v1.0.0"))

	// Log in.
	if err := os.Mkdir(filepath.Join(runUser, strconv.Itoa(os.Getuid())), 0o700); err != nil {
		t.Fatal(err)
	}
	paths, err := wire.PathsFor(e.db)
	if err != nil {
		t.Fatal(err)
	}
	if paths.Socket != e.paths.OtherSocket || paths.OtherSocket != e.paths.Socket || paths.Lock != e.paths.Lock {
		t.Fatalf("paths %+v and %+v", paths, e.paths)
	}
	if got := instance(t, e.dial("v1.0.0")); got != want {
		t.Errorf("client reached instance %s, want %s", got, want)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*lockWait)
	defer cancel()
	if err := Run(ctx, testOptions(e.db, "v1.0.0")); err != nil || ctx.Err() != nil {
		t.Errorf("second daemon: %v, %v", err, ctx.Err())
	}
	if _, err := os.Lstat(paths.Socket); err == nil {
		t.Error("a second daemon made its own socket")
	}

	// A dead daemon's socket in the other directory is not trusted.
	e.kill()
	if got := instance(t, e.dial("v1.0.0")); got == want {
		t.Error("still the killed daemon")
	}
	for path, exists := range map[string]bool{paths.Socket: true, paths.OtherSocket: false} {
		if _, err := os.Lstat(path); (err == nil) != exists {
			t.Errorf("%s exists = %v, want %v", path, err == nil, exists)
		}
	}
}

// The daemon must not pin its starter's working directory.
func TestDaemonRunsBesideItsDatabase(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	e := newEnv(t)
	e.dial("v1.0.0")
	cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", e.pid()))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Dir(e.paths.DB); cwd != want {
		t.Errorf("cwd = %s, want %s", cwd, want)
	}
}

func TestSocketIsTheUsersAlone(t *testing.T) {
	e := newEnv(t)
	e.dial("v1.0.0")
	for path, want := range map[string]os.FileMode{e.paths.Dir: 0o700, e.paths.Socket: 0o600} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %o, want %o", path, got, want)
		}
	}
}

// The test cannot run as another user, so it tells the daemon that the peer
// is one.
func TestAnotherUsersConnectionIsClosed(t *testing.T) {
	db := filepath.Join(t.TempDir(), "tend.db")
	paths, err := wire.PathsFor(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(paths.Lock) })
	opts := testOptions(db, "v1.0.0")
	opts.peerUID = func(*net.UnixConn) (int, error) { return os.Getuid() + 1, nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	nc := rawDial(t, paths)
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := wire.ReadFrame(nc); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("read = %v, want the connection closed", err)
	}
}

func rawDial(t *testing.T, paths wire.Paths) net.Conn {
	t.Helper()
	for range 500 {
		if nc, err := net.Dial("unix", paths.Socket); err == nil {
			t.Cleanup(func() { nc.Close() })
			return nc
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no socket")
	return nil
}

func send(t *testing.T, nc net.Conn, id int, method string, params any) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(wire.Message{
		JSONRPC: "2.0", ID: json.RawMessage(strconv.Itoa(id)), Method: method, Params: raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.WriteFrame(nc, api.FrameJSON, body); err != nil {
		t.Fatal(err)
	}
}

func receive(t *testing.T, nc net.Conn) wire.Message {
	t.Helper()
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, body, err := wire.ReadFrame(nc)
	if err != nil {
		t.Fatal(err)
	}
	var m wire.Message
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestProtocolOnTheWire(t *testing.T) {
	e := newEnv(t)
	e.dial("v1.0.0")
	nc := rawDial(t, e.paths)

	send(t, nc, 1, api.MethodDaemonStatus, api.Empty{})
	if m := receive(t, nc); m.Error == nil || m.Error.Kind() != api.ErrInvalid {
		t.Fatalf("status before hello = %+v", m)
	}
	send(t, nc, 2, api.MethodHello, api.HelloParams{ClientVersion: "v1.0.0", APIVersions: []int{api.Version}})
	if m := receive(t, nc); m.Error != nil {
		t.Fatal(m.Error)
	}
	send(t, nc, 3, "no.such", api.Empty{})
	if m := receive(t, nc); m.Error == nil || m.Error.Code != wire.CodeMethodNotFound {
		t.Fatalf("unknown method = %+v", m)
	}
	send(t, nc, 4, api.MethodRunList, api.Empty{})
	if m := receive(t, nc); m.Error == nil || m.Error.Kind() != api.ErrUnsupported {
		t.Fatalf("run.list = %+v", m)
	}

	send(t, nc, 5, api.MethodEventsSubscribe, api.Empty{})
	if m := receive(t, nc); m.Error != nil || string(m.ID) != "5" {
		t.Fatalf("subscribe = %+v", m)
	}
	snap := receive(t, nc)
	if want := `{"seq":1,"sessions":[],"runs":[],"approvals":[]}`; snap.Method != api.EventSnapshot || string(snap.Params) != want {
		t.Fatalf("snapshot = %s %s", snap.Method, snap.Params)
	}
	// A heartbeat repeats the seq of the last event.
	if m := receive(t, nc); m.Method != api.EventHeartbeat || string(m.Params) != `{"seq":1}` {
		t.Fatalf("heartbeat = %s %s", m.Method, m.Params)
	}
	e.write()
	for {
		m := receive(t, nc)
		if m.Method == api.EventHeartbeat {
			continue
		}
		if m.Method != api.EventTasksChanged || string(m.Params) != `{"seq":2}` {
			t.Fatalf("after a write = %s %s", m.Method, m.Params)
		}
		return
	}
}

func TestSubscriberReconnectsAfterTheDaemonIsKilled(t *testing.T) {
	e := newEnv(t)
	c := e.dial("v1.0.0")
	sub, err := c.Subscribe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, first := next[api.SnapshotEvent](t, sub)
	for i := range 2 {
		e.kill()
		_, again := next[api.SnapshotEvent](t, sub)
		if again.InstanceID == first.InstanceID {
			t.Fatalf("kill %d: the same instance", i)
		}
		first = again
		e.track(e.pid())
		e.write()
		next[api.TasksChangedEvent](t, sub)
	}
	// Ordinary calls carry on too.
	if got := instance(t, c); got != first.InstanceID {
		t.Errorf("call reached %s, want %s", got, first.InstanceID)
	}
}

func TestSubscriptionOutlastsSeveralHeartbeats(t *testing.T) {
	e := newEnv(t)
	sub, err := e.dial("v1.0.0").Subscribe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next[api.SnapshotEvent](t, sub)
	select {
	case ev := <-sub.Events():
		t.Fatalf("unexpected %s", ev.Name)
	case <-time.After(20 * testBeat):
	}
}

func randomFile(t *testing.T, size int) (string, []byte) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(rand.IntN(256))
	}
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, data
}

func openFile(t *testing.T, c *daemonclient.Client, path string, offset int64) *daemonclient.Stream {
	t.Helper()
	s, err := c.OpenStream(t.Context(), methodFile, fileParams{Path: path, Offset: offset})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAnUnreadStreamDelaysNothing(t *testing.T) {
	e := newEnv(t)
	c := e.dial("v1.0.0")
	sub, err := c.Subscribe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next[api.SnapshotEvent](t, sub)

	path, data := randomFile(t, 4<<20)
	stuck := openFile(t, c, path, 0)
	defer stuck.Close()

	other := openFile(t, c, path, 0)
	got, err := io.ReadAll(other)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("second stream: %d bytes, %v", len(got), err)
	}
	e.write()
	next[api.TasksChangedEvent](t, sub)
	// The same connection still answers, and the stuck stream has lost
	// nothing.
	instance(t, c)
	got, err = io.ReadAll(stuck)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("first stream: %d bytes, %v", len(got), err)
	}
}

func TestAFileStreamResumesFromAnyOffset(t *testing.T) {
	e := newEnv(t)
	c := e.dial("v1.0.0")
	path, data := randomFile(t, 2<<20)

	var got []byte
	for drops := 0; ; drops++ {
		s := openFile(t, c, path, int64(len(got)))
		if drops == 60 {
			rest, err := io.ReadAll(s)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, rest...)
			break
		}
		part := make([]byte, rand.IntN(60_000))
		n, err := io.ReadFull(s, part)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		got = append(got, part[:n]...)
		s.Close()
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes that differ from the file's %d", len(got), len(data))
	}
	for _, offset := range []int64{0, int64(len(data)), int64(len(data)) + 10} {
		rest, err := io.ReadAll(openFile(t, c, path, offset))
		if err != nil || !bytes.Equal(rest, data[min(offset, int64(len(data))):]) {
			t.Errorf("offset %d: %d bytes, %v", offset, len(rest), err)
		}
	}
}

// A followed file that is still being written, read across daemons that are
// killed under it, arrives whole.
func TestFollowCarriesOnAcrossKilledDaemons(t *testing.T) {
	e := newEnv(t)
	c := e.dial("v1.0.0")
	dir := t.TempDir()
	path, marker := filepath.Join(dir, "log"), filepath.Join(dir, "done")

	_, data := randomFile(t, 3<<20)
	written := make(chan error, 1)
	go func() {
		// The file does not exist when the stream opens.
		time.Sleep(50 * time.Millisecond)
		f, err := os.Create(path)
		if err != nil {
			written <- err
			return
		}
		defer f.Close()
		for i := 0; i < len(data); i += 64 << 10 {
			if _, err := f.Write(data[i:min(i+64<<10, len(data))]); err != nil {
				written <- err
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		written <- os.WriteFile(marker, nil, 0o600)
	}()

	r := c.Follow(t.Context(), methodFile, 0, func(offset int64) any {
		return fileParams{Path: path, Offset: offset, Until: marker}
	})
	defer r.Close()
	var got bytes.Buffer
	buf := make([]byte, 16<<10)
	killAt := []int{100_000, 1_000_000, 2_200_000}
	for {
		n, err := r.Read(buf)
		got.Write(buf[:n])
		if len(killAt) > 0 && got.Len() >= killAt[0] {
			killAt = killAt[1:]
			e.kill()
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	e.track(e.pid())
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatalf("got %d bytes that differ from the file's %d", got.Len(), len(data))
	}
}

func TestNoAPIVersionInCommonIsAClearError(t *testing.T) {
	for name, versions := range map[string][]int{"older client": {0}, "newer client": {99}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.dial("v1.0.0")
			before := e.pid()
			opts := e.options("v1.0.0")
			opts.APIVersions = versions
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			c, err := daemonclient.Dial(ctx, opts)
			if err == nil {
				c.Close()
				t.Fatal("dial succeeded")
			}
			var refused *wire.Error
			if !errors.As(err, &refused) || refused.Kind() != api.ErrUnsupported ||
				!strings.Contains(err.Error(), "no API version in common") {
				t.Fatalf("err = %v", err)
			}
			// An older client leaves the daemon alone.
			if versions[0] == 0 && e.pid() != before {
				t.Error("an older client restarted the daemon")
			}
		})
	}
}

func TestNewerClientRestartsAnOlderDaemon(t *testing.T) {
	e := newEnv(t)
	old := e.dial("v1.0.0")
	sub, err := old.Subscribe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, first := next[api.SnapshotEvent](t, sub)

	newer := e.dial("v1.1.0")
	hello, err := newer.Hello(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if hello.DaemonVersion != "v1.1.0" || hello.InstanceID == first.InstanceID {
		t.Fatalf("hello = %+v", hello)
	}
	// The older client follows to the new daemon and leaves it be.
	_, again := next[api.SnapshotEvent](t, sub)
	if again.InstanceID != hello.InstanceID {
		t.Errorf("subscriber is on %s, want %s", again.InstanceID, hello.InstanceID)
	}
	if got := instance(t, e.dial("v1.0.0")); got != hello.InstanceID {
		t.Errorf("an older client replaced the daemon")
	}
}

func TestStopAndRestart(t *testing.T) {
	e := newEnv(t)
	opts := e.options("v1.0.0")
	opts.NoStart = true
	if _, err := daemonclient.Dial(t.Context(), opts); !errors.Is(err, daemonclient.ErrNotRunning) {
		t.Fatalf("err = %v, want not running", err)
	}

	c := e.dial("v1.0.0")
	first := instance(t, c)
	if err := c.Restart(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.track(e.pid())
	if instance(t, c) == first {
		t.Error("restart kept the instance")
	}
	if err := c.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := daemonclient.Dial(t.Context(), opts); !errors.Is(err, daemonclient.ErrNotRunning) {
		t.Errorf("after stop, err = %v", err)
	}
	if !strings.Contains(e.log(), "daemon stopped") {
		t.Errorf("log: %s", e.log())
	}
}

func TestDaemonLeavesWhenItsSocketIsTaken(t *testing.T) {
	e := newEnv(t)
	c := e.dial("v1.0.0")
	pid := e.pid()
	if err := os.Remove(e.paths.Socket); err != nil {
		t.Fatal(err)
	}
	for range 500 {
		if syscall.Kill(pid, 0) != nil {
			instance(t, c) // and the next call starts another
			e.track(e.pid())
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the daemon is still running")
}
