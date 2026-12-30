// Package sessionhost runs agent sessions over ACP inside tend's daemon
// (tend task #332): the session.* methods and the permission requests in
// approval.*. Each agent is kept by a holder (internal/holder), so it goes
// on while the daemon is stopped, and the next one reads the holder's log
// to see where the conversation stands. The database says what is wanted
// (a prompt queued, a permission answered, a session asked to stop); a
// driver per holder sends it.
package sessionhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jwstover/tend/internal/acp"
	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/telemetry"
	"github.com/jwstover/tend/internal/workflow"
)

// Store is what the host asks of the database. *store.Store is the one
// used.
type Store interface {
	txStore
	SessionByStartRequest(ctx context.Context, key string) (task.Session, bool, error)
	HeldSessions(ctx context.Context) ([]task.Session, error)
	CreateAgentSession(ctx context.Context, s task.Session, startRequest string, prompt *task.SessionPrompt) (task.Session, error)
	HoldSession(ctx context.Context, id int64, holder string, status task.SessionStatus) (bool, error)
	ReleaseSession(ctx context.Context, id int64, holder string, status task.SessionStatus, errText string) (bool, error)
	CloseIdleSession(ctx context.Context, id int64, holder string) (bool, error)
	ApplySessionUpdate(ctx context.Context, id int64, holder string, u task.SessionUpdate) error
	QueuePrompt(ctx context.Context, p task.SessionPrompt, holder string) error
	PromptByRequest(ctx context.Context, deviceID, requestID string) (task.SessionPrompt, bool, error)
	PermissionByRPC(ctx context.Context, holder, rpcID string) (task.SessionPermission, bool, error)
	SessionBrief(ctx context.Context, taskID int64) (task.SessionBrief, error)
	ListProjects(ctx context.Context) ([]task.Project, error)

	HolderTranscript(ctx context.Context, holder string) (task.HolderTranscript, bool, error)
	SessionTranscript(ctx context.Context, sessionID int64) (task.SessionTranscript, error)
	UnfinishedTranscripts(ctx context.Context) ([]string, error)
	CommitTranscript(ctx context.Context, t task.HolderTranscript) (bool, error)
	PromptDevice(ctx context.Context, sessionID, promptID int64) (string, error)
	SweepTranscripts(ctx context.Context) error

	// For the sessions of workflow steps.
	GetStep(ctx context.Context, id int64) (workflow.Step, error)
	StepRunSessions(ctx context.Context, stepRunID int64) ([]task.Session, error)
	StepRunTranscripts(ctx context.Context, stepRunID int64) ([]task.StepTranscript, error)
	SessionPrompts(ctx context.Context, sessionID int64) ([]task.SessionPrompt, error)
	CutPrompt(ctx context.Context, id int64) error
	AdoptStepSession(ctx context.Context, id int64) (bool, error)
	SetStepSessionOptions(ctx context.Context, id int64, model, mode string) error
	AddStepRunEvents(ctx context.Context, stepRunID int64, evs []workflow.StepEvent) error
}

// txStore is what a Write action writes through, and what records are read
// from.
type txStore interface {
	GetSession(ctx context.Context, id int64) (task.Session, error)
	AllSessions(ctx context.Context) ([]task.Session, error)
	ListSessionsForTask(ctx context.Context, taskID int64) ([]task.Session, error)
	GetTask(ctx context.Context, id int64) (task.Task, error)
	OpenPrompt(ctx context.Context, sessionID int64) (task.SessionPrompt, bool, error)
	InterruptSession(ctx context.Context, id int64) error
	EndSession(ctx context.Context, id int64) error
	GetPermission(ctx context.Context, id int64) (task.SessionPermission, error)
	OpenPermissions(ctx context.Context, sessionID int64) ([]task.SessionPermission, error)
	AnswerPermission(ctx context.Context, id int64, option, deviceID string) (bool, error)
	GetRun(ctx context.Context, id int64) (workflow.Run, error)
	GetStepRun(ctx context.Context, id int64) (workflow.StepRun, error)
}

// Holders starts and finds holders. *holder.Manager is the one used.
type Holders interface {
	Start(ctx context.Context, req holder.Request) (*holder.Holder, error)
	Lookup(device, request string) (*holder.Holder, holder.Outcome)
}

// The times a host works to unless told otherwise.
const (
	DefaultIdleAfter    = 30 * time.Minute
	DefaultRecapTimeout = 90 * time.Second
	// DefaultAnswerTimeout bounds what an agent is given to get ready, or
	// to answer a change of its options.
	DefaultAnswerTimeout = 2 * time.Minute
	// DefaultStopTimeout is how long a stopped session waits for its
	// agent to end the turn it was interrupted in.
	DefaultStopTimeout = 15 * time.Second
	defaultTick        = 2 * time.Second
	// DefaultBackgroundSettle is generous: a step ended early is worse than
	// one that ends a little late.
	DefaultBackgroundSettle = 10 * time.Second
)

// Host is the daemon's sessions.
type Host struct {
	agents map[string]acpagent.Agent
	log    *slog.Logger

	idleAfter, recapTimeout, tick time.Duration
	answerTimeout, stopTimeout    time.Duration
	backgroundSettle              time.Duration
	// MCP is the MCP server a session on a task is given.
	mcp func(taskID int64) acp.MCPServer

	store   Store
	dbPath  string // which the transcripts are kept beside
	holders Holders
	// found are the holders there were when the daemon started.
	found []*holder.Holder

	ctx    context.Context // the drivers'
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wake   chan struct{}

	mu       sync.Mutex
	drivers  map[string]*driver // by holder
	locks    map[int64]*sync.Mutex
	files    map[int64]*sync.Mutex        // by session: who writes its transcript
	partials map[int64]api.TranscriptItem // by session: the message being written

	notify func(ctx context.Context, taskID int64, asked string)
	// telemetry receives what steps' agents export, when wanted; rcv is it,
	// once started.
	telemetry bool
	rcv       *telemetry.Receiver
	// legacy deals with steps `claude -p` left running.
	legacy Legacy

	sentSessions    map[int64]string // Work's own
	sentPermissions map[int64]string
}

// Config is what a host is made with. Agents is required; a zero time is the
// default.
type Config struct {
	Agents       map[string]acpagent.Agent
	Logger       *slog.Logger
	IdleAfter    time.Duration
	RecapTimeout time.Duration
	// AnswerTimeout and StopTimeout bound waiting on a silent agent.
	AnswerTimeout, StopTimeout time.Duration
	// BackgroundSettle is how long after a background command of a workflow
	// step ends its agent is given to wake and go on by itself.
	BackgroundSettle time.Duration
	// Tick is how often a driver looks for what has fallen due.
	Tick time.Duration
	// Notify tells the user a workflow step is waiting for a permission.
	Notify func(ctx context.Context, taskID int64, asked string)
	// Telemetry has steps' agents export OpenTelemetry to the host.
	Telemetry bool
	// Legacy deals with what `claude -p` left running; nil for none.
	Legacy Legacy
}

// New builds a host.
func New(c Config) *Host {
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &Host{
		agents: c.Agents, log: c.Logger, notify: c.Notify, telemetry: c.Telemetry, legacy: c.Legacy,
		idleAfter: c.IdleAfter, recapTimeout: c.RecapTimeout, tick: c.Tick,
		answerTimeout: c.AnswerTimeout, stopTimeout: c.StopTimeout,
		backgroundSettle: c.BackgroundSettle,
		ctx:              ctx, cancel: cancel, wake: make(chan struct{}, 1),
		drivers: map[string]*driver{}, locks: map[int64]*sync.Mutex{},
		files: map[int64]*sync.Mutex{}, partials: map[int64]api.TranscriptItem{},
		sentSessions: map[int64]string{}, sentPermissions: map[int64]string{},
	}
	if h.idleAfter <= 0 {
		h.idleAfter = DefaultIdleAfter
	}
	if h.recapTimeout <= 0 {
		h.recapTimeout = DefaultRecapTimeout
	}
	if h.answerTimeout <= 0 {
		h.answerTimeout = DefaultAnswerTimeout
	}
	if h.stopTimeout <= 0 {
		h.stopTimeout = DefaultStopTimeout
	}
	if h.backgroundSettle <= 0 {
		h.backgroundSettle = DefaultBackgroundSettle
	}
	if h.tick <= 0 {
		h.tick = defaultTick
	}
	return h
}

// Attach gives the host its database, its holders and the holders found
// running or ended when the daemon started.
func (h *Host) Attach(s Store, dbPath string, holders Holders, found []*holder.Holder) {
	h.store, h.holders, h.found = s, holders, found
	h.dbPath = dbPath
	h.mcp = tendMCP(dbPath)
}

// Close stops the drivers. The holders, and their agents, go on.
func (h *Host) Close() {
	h.cancel()
	h.wg.Wait()
	h.closeReceiver()
}

// tendMCP is this program as the MCP server of a task.
func tendMCP(dbPath string) func(int64) acp.MCPServer {
	exe, err := os.Executable()
	if err != nil {
		exe = "tend"
	}
	// A replaced binary reads as "<path> (deleted)" on Linux; the new one
	// is at the path.
	exe = strings.TrimSuffix(exe, " (deleted)")
	return func(taskID int64) acp.MCPServer {
		return acp.MCPServer{
			Name: "tend", Command: exe,
			Args: []string{"--db", dbPath, "mcp", "--task-id", strconv.FormatInt(taskID, 10)},
			Env:  []acp.EnvVar{},
		}
	}
}

// setupParams are what a session is made or resumed with.
func (h *Host) setupParams(ctx context.Context, s setup) acp.Setup {
	out := acp.Setup{Cwd: s.cwd, MCPServers: []acp.MCPServer{h.mcp(s.taskID)}, Meta: s.agent.Meta()}
	if s.step != nil {
		stepParams(&out, s)
		return out
	}
	// The brief is a convenience, never a condition of the session.
	if brief, err := h.store.SessionBrief(ctx, s.taskID); err == nil {
		out.System = acp.Append(task.SessionSystemPrompt(brief))
	} else {
		h.log.Warn("no task brief for a session", "task", s.taskID, "err", err)
	}
	return out
}

// drive starts the driver of a holder, or returns the one it has.
func (h *Host) drive(hd *holder.Holder, s setup) *driver {
	h.mu.Lock()
	defer h.mu.Unlock()
	if d := h.drivers[hd.RequestID()]; d != nil {
		return d
	}
	d := &driver{
		h: h, holder: hd, setup: s, log: &logger{h.log, hd.RequestID()},
		kick: make(chan struct{}, 1), changes: make(chan *options), stops: make(chan string, 8),
		ready: make(chan struct{}), gone: make(chan struct{}),
		conv: newConversation(), inflight: map[string]bool{},
	}
	h.drivers[d.name()] = d
	h.wg.Go(func() {
		d.run(h.ctx)
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.drivers[d.name()] == d {
			delete(h.drivers, d.name())
		}
	})
	return d
}

func (h *Host) driverOf(name string) *driver {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.drivers[name]
	if d == nil {
		return nil
	}
	select {
	case <-d.gone:
		return nil
	default:
		return d
	}
}

// changed has Work look at the records again.
func (h *Host) changed() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *Host) kickAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, d := range h.drivers {
		d.poke()
	}
}

func (d *driver) poke() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// lock serializes what starts and stops one session's holders.
func (h *Host) lock(sessionID int64) (unlock func()) {
	m := h.mutex(sessionID)
	m.Lock()
	return m.Unlock
}

func (h *Host) mutex(sessionID int64) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.locks[sessionID]
	if m == nil {
		m = &sync.Mutex{}
		h.locks[sessionID] = m
	}
	return m
}

// wait waits for a driver's session to be ready.
func wait(ctx context.Context, d *driver) error {
	select {
	case <-d.ready:
		return d.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// requestKey names what one request started, without the characters a
// request id may have that a holder's key may not.
func requestKey(prefix, device, request string) string {
	sum := sha256.Sum256([]byte(device + "\x00" + request))
	return prefix + hex.EncodeToString(sum[:12])
}

type logger struct {
	log    *slog.Logger
	holder string
}

func (l *logger) warn(msg string, err error)  { l.log.Warn(msg, "holder", l.holder, "err", err) }
func (l *logger) error(msg string, err error) { l.log.Error(msg, "holder", l.holder, "err", err) }

// attachHeld drives a session left with a holder and no driver. The caller
// holds the session's lock.
func (h *Host) attachHeld(ctx context.Context, sess task.Session) {
	sess, err := h.store.GetSession(ctx, sess.ID)
	if err != nil || sess.Holder == "" || h.driverOf(sess.Holder) != nil {
		return
	}
	release := func(why string) {
		if _, err := h.store.ReleaseSession(ctx, sess.ID, sess.Holder, task.SessionEnded, why); err != nil {
			h.log.Error("ending a session", "session", sess.ID, "err", err)
		}
	}
	a, ok := h.agents[sess.Agent]
	hd, outcome := h.holders.Lookup("", sess.Holder)
	switch {
	case outcome == holder.NotCreated:
		release("the agent was never started")
		h.neverStarted(ctx, sess.ID, sess.Holder)
	case outcome != holder.Created:
		h.log.Error("cannot tell whether a session has its holder", "session", sess.ID)
	case !ok:
		release("this tend cannot run the agent " + sess.Agent)
		if err := h.removeHolder(ctx, hd); err != nil && !errors.Is(err, context.Canceled) {
			h.log.Error("removing a holder", "session", sess.ID, "err", err)
		}
	default:
		h.drive(hd, setup{sessionID: sess.ID, agent: a, taskID: sess.TaskID, cwd: sess.Cwd})
	}
}
