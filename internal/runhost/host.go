package runhost

// The supervisor. The database is the queue: a change to a run is a write,
// and this looks at what is there and makes sure every run that should be
// moving has a runner.Runner driving it. That is also crash recovery, since
// a daemon that has just started is driving nothing.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemon"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/usage"
	"github.com/jwstover/tend/internal/workflow"
)

// Store is what the daemon's workflow side needs. *store.Store satisfies
// it.
type Store interface {
	runner.Store
	ControlStore
	recordStore
	ListActiveRuns(ctx context.Context) ([]workflow.Run, error)
	ListRuns(ctx context.Context) ([]workflow.Run, error)
	ListRunsForTask(ctx context.Context, taskID int64) ([]workflow.Run, error)
}

// Exec runs steps in processes that can outlive the daemon.
// sessionhost.Steps is the one used.
type Exec interface {
	runner.Exec
	runner.Recoverer
	runner.Releaser
	runner.Accountant
	Stop(logPath string)
	Leftovers() []runner.Leftover
}

const (
	// reconcileEvery catches what no write announces: a tmux session from
	// before the daemon going away, and a failed start due another try.
	reconcileEvery = time.Second
	// retryAfter is how long a run whose driver gave up with an error is
	// left alone.
	retryAfter = 5 * time.Second
)

// Host drives the live runs of one database. Attach the store before the
// daemon calls anything.
type Host struct {
	store Store
	exec  Exec
	log   *slog.Logger
	// tmux reports a tmux session hosting a runner for the run.
	tmux func(run workflow.Run) bool

	mu       sync.Mutex
	drivers  map[int64]*driver
	cooldown map[int64]time.Time
	steps    map[int64]int // step runs with a process being run or waited for
	// leftovers are the steps an earlier daemon left running, by run, until
	// a sweep finds them unwanted and stops them.
	leftovers map[int64][]runner.Leftover
	exited    chan struct{}
	wg        sync.WaitGroup

	// What was last published, by id; the supervisor goroutine's alone.
	sentRuns      map[int64]string
	sentApprovals map[int64]string
}

type driver struct{ wake chan struct{} }

// New builds a host that runs steps with exec. A nil logger logs nothing.
func New(exec Exec, log *slog.Logger) *Host {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Host{
		exec: exec, log: log, tmux: tmuxRunner,
		drivers: map[int64]*driver{}, cooldown: map[int64]time.Time{}, steps: map[int64]int{},
		leftovers: map[int64][]runner.Leftover{},
		exited:    make(chan struct{}, 1), sentRuns: map[int64]string{}, sentApprovals: map[int64]string{},
	}
}

// Attach gives the host its database, which its Exec must know by then. It
// also looks for steps an earlier daemon left running, so that they count as
// driven before the first request is answered.
func (h *Host) Attach(s Store) {
	h.store = s
	for _, l := range h.exec.Leftovers() {
		h.leftovers[l.RunID] = append(h.leftovers[l.RunID], l)
	}
}

// tmuxRunner asks tmux whether a runner from before the daemon is hosting
// the run. A run that records a session is taken to be alive when tmux
// cannot be asked: driving it twice is worse than leaving it.
func tmuxRunner(run workflow.Run) bool {
	if !agent.TmuxInstalled() {
		return run.TmuxSession != ""
	}
	conf, err := agent.WriteConfig()
	if err != nil {
		return run.TmuxSession != ""
	}
	return agent.HasSession(agent.RunnerSessionName(run.ID), conf)
}

// driving reports that a process may be working on the run: it has a driver,
// or a step an earlier daemon left running.
func (h *Host) driving(id int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.drivers[id] != nil || len(h.leftovers[id]) > 0
}

func (h *Host) executing(stepRunID int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.steps[stepRunID] > 0
}

// Work drives runs until ctx ends, then lets go of them: steps in a unit
// keep running for the next daemon.
func (h *Host) Work(ctx context.Context, bus daemon.Bus) {
	base, cancel := context.WithCancelCause(context.Background())
	defer func() {
		cancel(runner.ErrDetach)
		h.wg.Wait()
	}()
	tick := time.NewTicker(reconcileEvery)
	defer tick.Stop()
	for ctx.Err() == nil {
		h.stopLeftovers(ctx)
		h.reconcile(ctx, base)
		h.publish(ctx, bus)
		select {
		case <-ctx.Done():
		case <-bus.Changed():
			h.wake()
		case <-h.exited:
		case <-tick.C:
		}
	}
}

// stopLeftovers stops the steps an earlier daemon left running whose runs
// have been paused or have ended, before this daemon started or since: no
// driver is started for such a run. A run that goes on has one, which waits
// for the step itself.
func (h *Host) stopLeftovers(ctx context.Context) {
	h.mu.Lock()
	var ids []int64
	for id := range h.leftovers {
		if h.drivers[id] == nil {
			ids = append(ids, id)
		}
	}
	h.mu.Unlock()
	for _, id := range ids {
		run, err := h.store.GetRun(ctx, id)
		switch {
		case errors.Is(err, workflow.ErrRunNotFound):
		case err != nil:
			if ctx.Err() == nil {
				h.log.Error("looking for leftover steps", "run", id, "err", err)
			}
			continue
		case run.State != workflow.RunPaused && !run.State.Terminal():
			continue
		}
		h.stopLeftover(id)
	}
}

// stopLeftover stops what is left of a run's steps. It stands in for the
// run's driver meanwhile, so that a resume waits until they are gone.
func (h *Host) stopLeftover(runID int64) {
	h.mu.Lock()
	h.drivers[runID] = &driver{wake: make(chan struct{}, 1)}
	left := h.leftovers[runID]
	h.mu.Unlock()
	h.wg.Go(func() {
		for _, l := range left {
			h.log.Info("stopping a step nothing wants", "run", runID, "step_run", l.StepRunID)
			h.exec.Stop(l.LogPath)
		}
		h.mu.Lock()
		delete(h.leftovers, runID)
		delete(h.drivers, runID)
		h.mu.Unlock()
		h.signalExited()
	})
}

func (h *Host) signalExited() {
	select {
	case h.exited <- struct{}{}:
	default:
	}
}

func (h *Host) wake() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, d := range h.drivers {
		select {
		case d.wake <- struct{}{}:
		default:
		}
	}
}

// reconcile starts a driver for every run that should have one.
func (h *Host) reconcile(ctx, base context.Context) {
	runs, err := h.store.ListActiveRuns(ctx)
	if err != nil {
		if ctx.Err() == nil {
			h.log.Error("listing live runs", "err", err)
		}
		return
	}
	for _, run := range runs {
		h.mu.Lock()
		busy := h.drivers[run.ID] != nil || time.Now().Before(h.cooldown[run.ID])
		h.mu.Unlock()
		if busy {
			continue
		}
		switch run.State {
		case workflow.RunPending:
			if !h.tmux(run) {
				h.drive(base, run.ID, false)
			}
		case workflow.RunRunning, workflow.RunWaitingReview:
			// A run that records a tmux session belongs to a runner from
			// before the daemon. It finishes there, and one that died waits
			// for `tend workflow resume`, as it did then.
			if run.TmuxSession == "" && !h.tmux(run) {
				h.drive(base, run.ID, true)
			}
		}
	}
}

func (h *Host) drive(base context.Context, runID int64, takeover bool) {
	d := &driver{wake: make(chan struct{}, 1)}
	h.mu.Lock()
	h.drivers[runID] = d
	h.mu.Unlock()
	h.wg.Go(func() {
		log, closeLog := h.runLog(runID)
		defer closeLog()
		var err error
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("the runner panicked: %v", p)
				h.log.Error("running a workflow", "run", runID, "err", err)
				_ = h.store.FailRun(context.WithoutCancel(base), runID, err.Error())
			}
			h.mu.Lock()
			delete(h.drivers, runID)
			if err != nil && !errors.Is(err, runner.ErrRunFailed) {
				h.cooldown[runID] = time.Now().Add(retryAfter)
			}
			h.mu.Unlock()
			h.signalExited()
		}()
		r := &runner.Runner{Store: h.store, Exec: tracked{h}, Log: log, Wake: d.wake, KeepPaused: true}
		err = r.Run(base, runID, takeover)
		if err != nil && base.Err() == nil {
			h.log.Info("a run stopped", "run", runID, "err", err)
		}
	})
}

// runLog is the run's runner.log; a log that cannot be opened is no log.
func (h *Host) runLog(runID int64) (io.Writer, func()) {
	path, err := agent.RunnerLogPath(runID)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o755)
	}
	if err != nil {
		return io.Discard, func() {}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return io.Discard, func() {}
	}
	return f, func() { f.Close() }
}

// tracked is the host's Exec as a runner sees it: it notes which step runs
// have a process, so a log stream knows whether more is coming.
type tracked struct{ h *Host }

func (t tracked) Check() error { return t.h.exec.Check() }

func (t tracked) mark(stepRunID int64, by int) {
	t.h.mu.Lock()
	defer t.h.mu.Unlock()
	if t.h.steps[stepRunID] += by; t.h.steps[stepRunID] <= 0 {
		delete(t.h.steps, stepRunID)
	}
}

func (t tracked) Run(ctx context.Context, req runner.StepExec) (agent.HeadlessResult, error) {
	t.mark(req.StepRun.ID, 1)
	defer t.mark(req.StepRun.ID, -1)
	return t.h.exec.Run(ctx, req)
}

func (t tracked) Recover(ctx context.Context, req runner.StepExec) (runner.Recovery, error) {
	t.mark(req.StepRun.ID, 1)
	defer t.mark(req.StepRun.ID, -1)
	return t.h.exec.Recover(ctx, req)
}

func (t tracked) Release(ctx context.Context, sr workflow.StepRun) error {
	return t.h.exec.Release(ctx, sr)
}

func (t tracked) Usage(ctx context.Context, sr workflow.StepRun) (usage.Tokens, error) {
	return t.h.exec.Usage(ctx, sr)
}

// publish sends run.changed and approval.changed for what differs from
// what was last sent.
func (h *Host) publish(ctx context.Context, bus daemon.Bus) {
	if err := h.publishRuns(ctx, bus); err != nil && ctx.Err() == nil {
		h.log.Error("publishing runs", "err", err)
	}
	if err := h.publishApprovals(ctx, bus); err != nil && ctx.Err() == nil {
		h.log.Error("publishing approvals", "err", err)
	}
}

func (h *Host) publishRuns(ctx context.Context, bus daemon.Bus) error {
	runs, err := h.store.ListActiveRuns(ctx)
	if err != nil {
		return err
	}
	live := map[int64]bool{}
	for _, run := range runs {
		live[run.ID] = true
	}
	// One that was live and is not is sent once more, as it ended.
	for id := range h.sentRuns {
		if !live[id] {
			run, err := h.store.GetRun(ctx, id)
			if errors.Is(err, workflow.ErrRunNotFound) {
				delete(h.sentRuns, id)
				continue
			}
			if err != nil {
				return err
			}
			runs = append(runs, run)
		}
	}
	for _, run := range runs {
		rec, err := runRecord(ctx, h.store, run, h.driving(run.ID))
		if err != nil {
			return err
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if h.sentRuns[run.ID] != string(b) {
			bus.Publish(api.EventRunChanged, string(rec.ID), func(seq uint64) any {
				return api.RunChangedEvent{Seq: seq, Run: rec}
			})
		}
		h.sentRuns[run.ID] = string(b)
		if !live[run.ID] {
			delete(h.sentRuns, run.ID)
		}
	}
	return nil
}

func (h *Host) publishApprovals(ctx context.Context, bus daemon.Bus) error {
	open, err := h.store.OpenApprovals(ctx, 0)
	if err != nil {
		return err
	}
	send := func(a workflow.Approval) error {
		rec, err := approvalRecord(ctx, h.store, a)
		if err != nil {
			return err
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if h.sentApprovals[a.ID] != string(b) {
			bus.Publish(api.EventApprovalChanged, string(rec.ID), func(seq uint64) any {
				return api.ApprovalChangedEvent{Seq: seq, Approval: rec}
			})
		}
		h.sentApprovals[a.ID] = string(b)
		return nil
	}
	still := map[int64]bool{}
	for _, a := range open {
		still[a.ID] = true
		if err := send(a); err != nil {
			return err
		}
	}
	for id := range h.sentApprovals {
		if still[id] {
			continue
		}
		a, err := h.store.GetApproval(ctx, id)
		if err == nil && a.AnsweredAt != nil {
			err = send(a)
		}
		if err != nil && !errors.Is(err, workflow.ErrApprovalNotFound) {
			return err
		}
		delete(h.sentApprovals, id)
	}
	return nil
}
