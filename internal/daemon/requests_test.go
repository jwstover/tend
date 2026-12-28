package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/request"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/wire"
)

// Made-up actions. The outside one appends a line to a file, so how often it
// happened can be counted; the database one adds a task.
const (
	methodOutside = "test.outside"
	methodBlind   = "test.blind" // its check never can tell
	methodWrite   = "test.write"
	methodRefuse  = "test.refuse"

	// envCrash names the points at which a daemon process kills itself,
	// comma separated; each fires once per database.
	envCrash = "TEND_TEST_DAEMON_CRASH"
)

type madeUp struct {
	RequestID api.RequestID `json:"request_id,omitempty"`
	Name      string        `json:"name"`
	// SleepMS makes the action slow enough for calls to overlap.
	SleepMS int `json:"sleep_ms,omitempty"`
}

type madeUpResult struct {
	Name string `json:"name"`
}

// crash kills this daemon process the first time it reaches point, if the
// test asked for that.
func crash(dbPath, point string) {
	if !slices.Contains(strings.Split(os.Getenv(envCrash), ","), point) {
		return
	}
	f, err := os.OpenFile(dbPath+".crashed."+point, os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return // fired before
	}
	f.Close()
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	select {} // nothing more happens here
}

// crashingRequests kills the daemon around each save.
type crashingRequests struct{ *store.Store }

func (c crashingRequests) SaveRequest(ctx context.Context, r request.Record) error {
	db := os.Getenv(envDB)
	crash(db, "before-save")
	err := c.Store.SaveRequest(ctx, r)
	crash(db, "after-save")
	return err
}

func (c crashingRequests) WriteRequest(ctx context.Context, r request.Record,
	do func(context.Context, request.Tx) ([]byte, error),
) error {
	db := os.Getenv(envDB)
	crash(db, "before-write")
	err := c.Store.WriteRequest(ctx, r, func(ctx context.Context, tx request.Tx) ([]byte, error) {
		crash(db, "in-tx-before-action")
		result, err := do(ctx, tx)
		crash(db, "in-tx-after-action")
		return result, err
	})
	crash(db, "after-commit")
	return err
}

func (c crashingRequests) FinishRequest(ctx context.Context, r request.Record) error {
	db := os.Getenv(envDB)
	crash(db, "before-finish")
	err := c.Store.FinishRequest(ctx, r)
	crash(db, "after-finish")
	return err
}

func effectsPath(dbPath string) string { return dbPath + ".effects" }

// effects is how often the outside action happened, per request.
func effects(dbPath, line string) int {
	data, _ := os.ReadFile(effectsPath(dbPath))
	n := 0
	for l := range strings.Lines(string(data)) {
		if strings.TrimSpace(l) == line {
			n++
		}
	}
	return n
}

func testActions(dbPath string) map[string]Action {
	decode := func(req Request) (p madeUp, err error) {
		err = json.Unmarshal(req.Params, &p)
		return p, err
	}
	do := func(_ context.Context, req Request) (any, error) {
		p, err := decode(req)
		if err != nil {
			return nil, err
		}
		crash(dbPath, "before-effect")
		time.Sleep(time.Duration(p.SleepMS) * time.Millisecond)
		f, err := os.OpenFile(effectsPath(dbPath), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if _, err := fmt.Fprintln(f, req.ID); err != nil {
			return nil, err
		}
		crash(dbPath, "after-effect")
		return madeUpResult{Name: p.Name}, nil
	}
	return map[string]Action{
		methodOutside: {Do: do, Check: func(_ context.Context, req Request) (Outcome, any, error) {
			crash(dbPath, "in-check")
			if effects(dbPath, string(req.ID)) == 0 {
				return DidNotHappen, nil, nil
			}
			p, err := decode(req)
			return Happened, madeUpResult{Name: p.Name}, err
		}},
		methodBlind: {
			Do: do,
			Check: func(context.Context, Request) (Outcome, any, error) {
				return CannotTell, nil, nil
			},
			Hint: "Look in the effects file.",
		},
		methodWrite: {Write: func(ctx context.Context, tx request.Tx, req Request) (any, error) {
			p, err := decode(req)
			if err != nil {
				return nil, err
			}
			time.Sleep(time.Duration(p.SleepMS) * time.Millisecond)
			if _, err := tx.(*store.Store).AddTask(ctx, string(req.ID)); err != nil {
				return nil, err
			}
			return madeUpResult{Name: p.Name}, nil
		}},
		methodRefuse: {Write: func(ctx context.Context, tx request.Tx, req Request) (any, error) {
			if _, err := tx.(*store.Store).AddTask(ctx, string(req.ID)); err != nil {
				return nil, err
			}
			return nil, wire.Errorf(api.ErrEnded, "refused at %s", time.Now().Format(time.RFC3339Nano))
		}},
	}
}

// writes is how many tasks the database action added for a request.
func (e *env) writes(id api.RequestID) int {
	e.t.Helper()
	s, err := store.Open(e.t.Context(), e.db)
	if err != nil {
		e.t.Fatal(err)
	}
	defer s.Close()
	tasks, err := s.ListLive(e.t.Context(), nil)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, task := range tasks {
		if task.Title == string(id) {
			n++
		}
	}
	return n
}

func (e *env) saved(id api.RequestID) (request.Record, bool) {
	e.t.Helper()
	s, err := store.Open(e.t.Context(), e.db)
	if err != nil {
		e.t.Fatal(err)
	}
	defer s.Close()
	r, ok, err := s.Request(e.t.Context(), "", string(id))
	if err != nil {
		e.t.Fatal(err)
	}
	return r, ok
}

func call(t *testing.T, c *daemonclient.Client, method string, params any) (madeUpResult, error) {
	t.Helper()
	var res madeUpResult
	err := c.Call(t.Context(), method, params, &res)
	return res, err
}

func kindOf(err error) api.ErrorKind {
	var refused *wire.Error
	if errors.As(err, &refused) {
		return refused.Kind()
	}
	return ""
}

func TestARepeatGetsTheFirstResult(t *testing.T) {
	e := newEnv(t)
	c := e.dial("v1.0.0")
	for method, happened := range map[string]func(api.RequestID) int{
		methodOutside: func(id api.RequestID) int { return effects(e.db, string(id)) },
		methodWrite:   e.writes,
	} {
		id := daemonclient.NewRequestID()
		for i := range 3 {
			res, err := call(t, c, method, madeUp{RequestID: id, Name: "first"})
			if err != nil || res.Name != "first" {
				t.Fatalf("%s call %d: %+v, %v", method, i, res, err)
			}
		}
		if n := happened(id); n != 1 {
			t.Errorf("%s happened %d times", method, n)
		}
	}
}

func TestARefusalIsRepeatedAndWritesNothing(t *testing.T) {
	e := newEnv(t)
	c := e.dial("v1.0.0")
	id := daemonclient.NewRequestID()
	_, first := call(t, c, methodRefuse, madeUp{RequestID: id})
	_, again := call(t, c, methodRefuse, madeUp{RequestID: id})
	if kindOf(first) != api.ErrEnded || again == nil || first.Error() != again.Error() {
		t.Errorf("errors %v and %v", first, again)
	}
	if n := e.writes(id); n != 0 {
		t.Errorf("a refused write left %d tasks", n)
	}
}

func TestCallsAtTheSameTimeActOnce(t *testing.T) {
	e := newEnv(t)
	// A client each: one client has one connection, answered in turn.
	clients := make([]*daemonclient.Client, 6)
	for i := range clients {
		clients[i] = e.dial("v1.0.0")
	}
	for _, method := range []string{methodOutside, methodWrite} {
		id := daemonclient.NewRequestID()
		var wg sync.WaitGroup
		for _, c := range clients {
			wg.Go(func() {
				res, err := call(t, c, method, madeUp{RequestID: id, Name: "once", SleepMS: 200})
				if err != nil || res.Name != "once" {
					t.Errorf("%s: %+v, %v", method, res, err)
				}
			})
		}
		wg.Wait()
		n := e.writes(id)
		if method == methodOutside {
			n = effects(e.db, string(id))
		}
		if n != 1 {
			t.Errorf("%s happened %d times", method, n)
		}
	}
}

func TestARequestIDIsForOneRequest(t *testing.T) {
	e := newEnv(t)
	c := e.dial("v1.0.0")
	id := daemonclient.NewRequestID()
	if _, err := call(t, c, methodOutside, madeUp{RequestID: id, Name: "a"}); err != nil {
		t.Fatal(err)
	}
	for name, try := range map[string]func() error{
		"other parameters": func() error {
			_, err := call(t, c, methodOutside, madeUp{RequestID: id, Name: "b"})
			return err
		},
		"another method": func() error {
			_, err := call(t, c, methodWrite, madeUp{RequestID: id, Name: "a"})
			return err
		},
		"no request_id": func() error {
			_, err := call(t, c, methodOutside, madeUp{Name: "a"})
			return err
		},
		"stop without one": func() error {
			return c.Call(t.Context(), api.MethodDaemonStop, api.Empty{}, nil)
		},
		"a run method without one": func() error {
			return c.Call(t.Context(), api.MethodRunPause, api.Empty{}, nil)
		},
	} {
		if err := try(); kindOf(err) != api.ErrInvalid {
			t.Errorf("%s: %v, want invalid", name, err)
		}
	}
	// The same parameters in another order are the same request.
	raw := json.RawMessage(fmt.Sprintf(`{"name":"a", "request_id":%q}`, id))
	if res, err := call(t, c, methodOutside, raw); err != nil || res.Name != "a" {
		t.Errorf("reordered: %+v, %v", res, err)
	}
	if n := effects(e.db, string(id)); n != 1 {
		t.Errorf("happened %d times", n)
	}
	// What the daemon does not do yet is not saved.
	run := daemonclient.NewRequestID()
	err := c.Call(t.Context(), api.MethodRunPause, api.RunActionParams{RequestID: run, RunID: "1"}, nil)
	if kindOf(err) != api.ErrUnsupported {
		t.Errorf("run.pause: %v", err)
	}
	if _, ok := e.saved(run); ok {
		t.Error("an unsupported request was saved")
	}
}

// The daemon kills itself at each point between saving a request and saving
// its result, and the request is sent again.
func TestKilledAtEveryPoint(t *testing.T) {
	const done, unknown = request.Done, request.Unknown
	tests := []struct {
		method, points string
		want           request.State
		// effect is how often it must have happened in the end.
		effect int
	}{
		{methodOutside, "before-save", done, 1},
		{methodOutside, "after-save", done, 1},
		{methodOutside, "before-effect", done, 1},
		{methodOutside, "after-effect", done, 1},
		{methodOutside, "before-finish", done, 1},
		{methodOutside, "after-finish", done, 1},
		// Killed again while recovering.
		{methodOutside, "after-save,in-check", done, 1},
		{methodOutside, "after-save,before-effect", done, 1},
		{methodOutside, "after-save,after-effect", done, 1},
		{methodOutside, "after-effect,before-finish", done, 1},
		{methodOutside, "after-save,after-finish", done, 1},

		{methodBlind, "before-save", done, 1},
		{methodBlind, "after-save", unknown, 0},
		{methodBlind, "before-effect", unknown, 0},
		{methodBlind, "after-effect", unknown, 1},
		{methodBlind, "before-finish", unknown, 1},
		{methodBlind, "after-finish", done, 1},
		{methodBlind, "after-effect,before-finish", unknown, 1},

		{methodWrite, "before-write", done, 1},
		{methodWrite, "in-tx-before-action", done, 1},
		{methodWrite, "in-tx-after-action", done, 1},
		{methodWrite, "after-commit", done, 1},
	}
	for _, tt := range tests {
		t.Run(tt.method+"/"+tt.points, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			opts := e.options("v1.0.0")
			command := opts.Command
			// Every daemon gets the points; each fires only once.
			opts.Command = func(db string) (*exec.Cmd, error) {
				cmd, err := command(db)
				if err == nil {
					cmd.Env = append(cmd.Env, envCrash+"="+tt.points)
				}
				return cmd, err
			}
			c := e.dialWith(opts)

			id := daemonclient.NewRequestID()
			params := madeUp{RequestID: id, Name: "made up"}
			var res madeUpResult
			var err error
			lost := 0
			for {
				res, err = call(t, c, tt.method, params)
				// A lost connection, or a daemon killed as it started.
				var answered *wire.Error
				if err == nil || errors.As(err, &answered) || lost > 3 {
					break
				}
				lost++
			}
			e.track(e.pid())
			if lost == 0 {
				t.Fatalf("the daemon was never killed: %v\n%s", err, e.log())
			}
			for _, point := range strings.Split(tt.points, ",") {
				if _, err := os.Stat(e.db + ".crashed." + point); err != nil {
					t.Errorf("point %s was not reached", point)
				}
			}

			check := func(res madeUpResult, err error) {
				t.Helper()
				switch tt.want {
				case done:
					if err != nil || res.Name != "made up" {
						t.Errorf("answer = %+v, %v\n%s", res, err, e.log())
					}
				case unknown:
					if kindOf(err) != api.ErrOutcomeUnknown ||
						!strings.Contains(err.Error(), "cannot tell whether "+tt.method+" happened") ||
						!strings.HasSuffix(err.Error(), "Look in the effects file.") {
						t.Errorf("answer = %v, want outcome_unknown\n%s", err, e.log())
					}
				}
			}
			check(res, err)
			check(call(t, c, tt.method, params))

			got := effects(e.db, string(id))
			if tt.method == methodWrite {
				got = e.writes(id)
			}
			if got != tt.effect {
				t.Errorf("happened %d times, want %d\n%s", got, tt.effect, e.log())
			}
			if r, _ := e.saved(id); r.State != tt.want {
				t.Errorf("saved state %q, want %q", r.State, tt.want)
			}
		})
	}
}

// A restarted daemon settles what was left without being asked.
func TestUnfinishedRequestsAreSettledAtStart(t *testing.T) {
	e := newEnv(t)
	s, err := store.Open(t.Context(), e.db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, method := range map[string]string{"notDone": methodOutside, "blind": methodBlind, "gone": "test.removed"} {
		r := request.Record{ID: id, Method: method, State: request.Pending,
			Params: []byte(`{"name":"x","request_id":"` + id + `"}`)}
		if err := s.SaveRequest(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	e.dial("v1.0.0")
	want := map[string]request.State{"notDone": request.Done, "blind": request.Unknown, "gone": request.Unknown}
	deadline := time.Now().Add(10 * time.Second)
	for {
		left, err := s.UnfinishedRequests(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still unfinished: %+v\n%s", left, e.log())
		}
		time.Sleep(10 * time.Millisecond)
	}
	for id, state := range want {
		if r, _, err := s.Request(t.Context(), "", id); err != nil || r.State != state {
			t.Errorf("%s = %q, %v; want %q", id, r.State, err, state)
		}
	}
	if n := effects(e.db, "notDone"); n != 1 {
		t.Errorf("happened %d times", n)
	}
}

// A change still running when the daemon is stopped is left for the next
// one, not recorded as failed.
func TestStoppingLeavesARunningActionToBeChecked(t *testing.T) {
	e := newEnv(t)
	c, other := e.dial("v1.0.0"), e.dial("v1.0.0")
	id := daemonclient.NewRequestID()
	params := madeUp{RequestID: id, Name: "slow", SleepMS: 500}
	first := make(chan error, 1)
	go func() {
		_, err := call(t, c, methodOutside, params)
		first <- err
	}()
	for {
		if _, ok := e.saved(id); ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := other.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Logf("the call cut off by the stop: %v", <-first)
	res, err := call(t, c, methodOutside, params)
	e.track(e.pid())
	if err != nil || res.Name != "slow" || effects(e.db, string(id)) != 1 {
		t.Errorf("answer = %+v, %v; happened %d times\n%s", res, err, effects(e.db, string(id)), e.log())
	}
}

func TestARepeatedStopDoesNotStopTheNextDaemon(t *testing.T) {
	e := newEnv(t)
	c := e.dial("v1.0.0")
	first := instance(t, c)
	for _, method := range []string{api.MethodDaemonStop, api.MethodDaemonRestart} {
		params := api.DaemonControlParams{RequestID: daemonclient.NewRequestID()}
		old := instance(t, c)
		pid := e.pid()
		if err := c.Call(t.Context(), method, params, nil); err != nil {
			t.Fatal(err)
		}
		for syscall.Kill(pid, 0) == nil && pid == e.pid() {
			time.Sleep(5 * time.Millisecond)
		}
		next := instance(t, c) // starts the successor
		e.track(e.pid())
		if next == old || next == first {
			t.Fatalf("%s did not stop the daemon", method)
		}
		if err := c.Call(t.Context(), method, params, nil); err != nil {
			t.Fatalf("repeated %s: %v", method, err)
		}
		time.Sleep(5 * testBeat)
		if got := instance(t, c); got != next {
			t.Errorf("a repeated %s stopped the successor", method)
		}
	}
}

// A client that leaves as soon as it has asked still gets its stop.
func TestStopIsCarriedOutWhenTheClientLeaves(t *testing.T) {
	e := newEnv(t)
	e.dial("v1.0.0")
	pid := e.pid()
	nc := rawDial(t, e.paths)
	send(t, nc, 1, api.MethodHello, api.HelloParams{ClientVersion: "v1.0.0", APIVersions: []int{api.Version}})
	receive(t, nc)
	send(t, nc, 2, api.MethodDaemonStop, api.DaemonControlParams{RequestID: daemonclient.NewRequestID()})
	nc.Close()
	for range 500 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("the daemon is still running\n%s", e.log())
}

func TestWiringMistakesAreRefused(t *testing.T) {
	write := Action{Write: testActions("")[methodWrite].Write}
	handler := func(context.Context, *Call) (any, error) { return nil, nil }
	for name, opts := range map[string]struct {
		actions  map[string]Action
		handlers map[string]Handler
	}{
		"empty action":         {actions: map[string]Action{"a": {}}},
		"Do without Check":     {actions: map[string]Action{"a": {Do: testActions("")[methodOutside].Do}}},
		"replacing stop":       {actions: map[string]Action{api.MethodDaemonStop: write}},
		"a change not saved":   {handlers: map[string]Handler{api.MethodRunStart: handler}},
		"action and a handler": {actions: map[string]Action{"a": write}, handlers: map[string]Handler{"a": handler}},
	} {
		if err := checkActions(opts.actions, opts.handlers); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := checkActions(testActions(""), nil); err != nil {
		t.Error(err)
	}
}
