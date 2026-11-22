package sessionhost

// One driver per holder: it holds the holder's only connection, folds its
// log, saves what that means, and decides what to send next. Everything it
// decides follows from the log and the database, so a daemon that takes
// over decides the same.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jwstover/tend/internal/acp"
	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/wire"
	"github.com/jwstover/tend/internal/workflow"
)

// setup is what a driver needs to bring a session up.
type setup struct {
	sessionID int64 // 0 until create has made the row
	agent     acpagent.Agent
	taskID    int64
	cwd       string
	// model and mode are wanted at the start; "" for the agent's default
	// model and asking mode.
	model, mode string
	// step is the step run of a workflow step's session, nil for any other.
	// Its system prompt and tools stand in for the task brief's, and it is
	// not recapped.
	step *workflow.StepRun
	// create makes the row of a new session, once it is ready.
	create func(ctx context.Context, externalID, model, mode string, offset int64) (task.Session, error)
}

// options is a change of model and mode asked of a running session.
type options struct {
	key         string // unique to the request
	model, mode string // "" keeps the current one
	done        chan error
}

type driver struct {
	h      *Host
	holder *holder.Holder
	setup  setup
	log    *logger

	kick    chan struct{}
	changes chan *options
	stops   chan string   // asks to stop what is left running
	ready   chan struct{} // closed once the session is ready, or cannot be
	gone    chan struct{} // closed when the driver has stopped
	err     error         // why it could not be; read after ready
	cause   error         // why it was stopped; read after gone
	// refused says the agent would not resume the session; read after ready.
	refused bool
	// after is what the agent does with no prompt open, for whoever waits
	// for a step to be over; nil until the log has been read.
	after atomic.Pointer[afterTurn]

	// Owned by the driver's goroutine.
	rec        recorder
	conv       *conversation
	conn       *holder.Conn
	offset     int64 // how far the log had been applied when attached
	until      int64 // nothing is sent before the log is read this far
	inflight   map[string]bool
	isReady    bool
	changing   *options
	stopAsked  []string  // requests to stop what is left running, not yet sent
	heldSince  time.Time // when holdBack began to stop what is running
	active     time.Time // when something last happened
	recapSince time.Time
	// When waiting on the agent began: to be ready, to answer a change of
	// options, to end a turn a stopped session was interrupted in.
	readySince, changeSince, stopSince time.Time
}

func (d *driver) name() string { return d.holder.RequestID() }

// run drives the holder until the session is over or ctx ends, which
// leaves the holder running for the next daemon.
func (d *driver) run(ctx context.Context) {
	defer close(d.gone)
	defer d.settle(errStopped)
	defer func() {
		if d.changing != nil {
			d.changing.done <- d.failure()
			d.changing = nil
		}
	}()

	if d.setup.sessionID != 0 {
		sess, err := d.h.store.GetSession(ctx, d.setup.sessionID)
		if err != nil {
			d.settle(err)
			return
		}
		d.offset = sess.LogOffset
		if sess.StepRunID != nil && d.setup.step == nil {
			sr, err := d.h.store.GetStepRun(ctx, *sess.StepRunID)
			if err != nil && !errors.Is(err, workflow.ErrStepRunNotFound) {
				d.settle(err)
				return
			}
			if err == nil {
				d.setup.step = &sr
			}
		}
	}
	size, err := d.holder.LogSize()
	if err != nil {
		d.fail(ctx, fmt.Errorf("reading the holder's log: %w", err))
		return
	}
	d.until = size

	records := make(chan holder.Record)
	lost := make(chan error, 1)
	attach := func(from int64) error {
		conn, err := d.holder.Attach(from)
		if err != nil {
			return err
		}
		d.conn = conn
		go func() {
			for {
				rec, err := conn.Next()
				if err != nil {
					if !errors.Is(err, io.EOF) {
						select {
						case lost <- err:
						case <-d.gone:
						}
					}
					return
				}
				select {
				case records <- rec:
				case <-d.gone:
					return
				}
			}
		}()
		return nil
	}
	if err := attach(0); err != nil {
		d.fail(ctx, err)
		return
	}
	defer func() { _ = d.conn.Close() }()

	tick := time.NewTicker(d.h.tick)
	defer tick.Stop()
	d.active = time.Now()
	d.readySince = d.active
	over := false
	if d.conv.next >= d.until {
		d.publish()
		over = d.step(ctx)
	}
	for !over {
		select {
		case <-ctx.Done():
			return
		case rec := <-records:
			recap := d.conv.recapping()
			events := d.conv.apply(rec)
			if d.conv.next >= d.until {
				d.publish()
			}
			d.record(ctx, rec)
			if len(events) > 0 {
				// tend's own recap does not make an idle session active.
				if !recap && !d.conv.recapping() {
					d.active = time.Now()
				}
				if err := d.save(ctx, rec.Next, events); err != nil {
					over = d.saveFailed(ctx, err)
					continue
				}
			}
			// Deciding reads the database, and most records are streamed
			// text that changes nothing.
			if d.conv.next >= d.until && (len(events) > 0 || rec.Next == d.until) {
				over = d.step(ctx)
			}
		case err := <-lost:
			d.log.warn("lost the holder, attaching again", err)
			_ = d.conn.Close()
			d.inflight = map[string]bool{}
			if err := attach(d.conv.next); err != nil {
				d.fail(ctx, err)
				return
			}
		case c := <-d.changes:
			if d.changing != nil {
				c.done <- wire.Errorf(api.ErrBusy, "the session's options are being changed already")
				continue
			}
			d.changing, d.changeSince = c, time.Now()
			over = d.step(ctx)
		case key := <-d.stops:
			d.stopAsked = append(d.stopAsked, key)
			if d.conv.next >= d.until {
				over = d.step(ctx)
			}
		case <-d.kick:
			if d.conv.next >= d.until {
				over = d.step(ctx)
			}
		case <-tick.C:
			if d.conv.next >= d.until {
				over = d.step(ctx)
			}
		}
	}
}

// afterTurn is what an agent does once its prompt is answered.
type afterTurn struct {
	working bool // it is taking a turn by itself
	running int  // what it has left running, that turn included
	changed time.Time
	own     *task.TurnResult // how the last turn it took by itself ended
}

func (d *driver) publish() {
	d.after.Store(&afterTurn{
		working: d.conv.working(), running: len(d.conv.background),
		changed: d.conv.backgroundAt, own: d.conv.own,
	})
}

var errStopped = errors.New("the tend daemon is stopping; send the request again")

// failure is why the driver stopped, for whoever still waits on it.
func (d *driver) failure() error {
	if d.cause != nil {
		return d.cause
	}
	return wire.Errorf(api.ErrEnded, "the session ended before the agent answered")
}

// settle ends the wait for readiness, once.
func (d *driver) settle(err error) {
	select {
	case <-d.ready:
	default:
		d.err = err
		close(d.ready)
	}
}

func (d *driver) saveFailed(ctx context.Context, err error) (over bool) {
	switch {
	case ctx.Err() != nil:
		return true
	case errors.Is(err, task.ErrSessionNotFound), errors.Is(err, task.ErrSessionChanged):
		// The task was deleted, or the holder is no longer the session's.
		d.remove(ctx)
		return true
	}
	// Left for the next daemon, which applies from where this one stopped.
	d.log.error("saving the session", err)
	d.settle(err)
	return true
}

// status is what the conversation says the agent is doing.
func (d *driver) status() task.SessionStatus {
	switch {
	case !d.isReady:
		return task.SessionStarting
	case strings.HasPrefix(d.conv.turn, keyRecap):
		return task.SessionIdle
	// An agent can ask with no prompt open, working of its own accord.
	case len(d.conv.permissions) > 0:
		return task.SessionBlocked
	case strings.HasPrefix(d.conv.turn, keyPrompt), d.conv.working():
		return task.SessionWorking
	}
	return task.SessionIdle
}

// save records what the events of the record ending at next mean. A record
// applied before is only folded.
func (d *driver) save(ctx context.Context, next int64, events []event) error {
	if d.setup.sessionID == 0 || next <= d.offset {
		return nil
	}
	u := task.SessionUpdate{Offset: next}
	changed := false
	var asked []*task.SessionPermission
	for _, e := range events {
		switch e.kind {
		case evPromptSent:
			if id, ok := promptID(e.key); ok {
				none := ""
				u.Prompt, u.PromptState, u.Error, changed = id, task.PromptTaken, &none, true
			}
		case evTurnDone:
			d.turnDone(e.key, &u)
			changed = true
		case evPermission:
			if d.conv.recapping() {
				continue // refused without asking
			}
			u.Permission, changed = permissionOf(e.rpcID, d.conv.permissions[e.rpcID]), true
			asked = append(asked, u.Permission)
		case evAnswered, evBackground:
			changed = true
		case evWithdrawn:
			u.Withdrawn, changed = e.rpcID, true
		case evConfig:
			if d.isReady {
				u.Model = d.model()
				u.Mode = d.conv.config[acp.OptionMode].CurrentValue
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	if d.isReady {
		u.Status = d.status()
	}
	if err := d.h.store.ApplySessionUpdate(context.WithoutCancel(ctx), d.setup.sessionID, d.name(), u); err != nil {
		return err
	}
	// A step waits on its permission with nobody watching.
	if d.setup.step != nil && d.h.notify != nil {
		for _, p := range asked {
			d.h.wg.Go(func() { d.h.notify(d.h.ctx, d.setup.taskID, p.Title) })
		}
	}
	return nil
}

func (d *driver) turnDone(key string, u *task.SessionUpdate) {
	rep := d.conv.reply[key]
	if id, ok := promptID(key); ok {
		u.Prompt, u.PromptState, u.Turn = id, task.PromptDone, d.setup.step == nil
		u.CancelPermissions = true
		u.Result = &task.TurnResult{}
		u.Result.Text, u.Result.Denials = d.conv.turnText()
		if rep.err != nil {
			message := d.explain(rep.err).Error()
			u.PromptState, u.Error, u.Result.Error = task.PromptFailed, &message, message
			u.Result.UsageLimit = usageLimit(rep.err)
			return
		}
		var r acp.PromptResult
		if json.Unmarshal(rep.result, &r) == nil {
			u.Result.StopReason = r.StopReason
		}
		return
	}
	// A recap. One that failed is not asked for again.
	recap := &task.SessionRecap{}
	if rep.err == nil {
		label, body := agent.ParseRecapResponse(d.conv.text.String())
		if body != "" {
			recap.Note = "[" + d.setup.agent.Title() + "] Session recap — " + body
			recap.Label = label
		}
	}
	u.Recap = recap
}

func promptID(key string) (int64, bool) {
	s, ok := strings.CutPrefix(key, keyPrompt)
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(s, 10, 64)
	return id, err == nil
}

const maxDetail = 16 << 10

func permissionOf(rpcID string, p permission) *task.SessionPermission {
	call := p.params.ToolCall
	title := call.Title
	if title == "" {
		title = call.Kind
	}
	if title == "" {
		title = "tool call"
	}
	detail := string(call.RawInput)
	if len(detail) > maxDetail {
		detail = detail[:maxDetail] + " …"
	}
	out := &task.SessionPermission{RPCID: rpcID, Title: title, Detail: detail, Options: []task.PermissionOption{}}
	for _, o := range p.params.Options {
		out.Options = append(out.Options, task.PermissionOption{ID: o.OptionID, Label: o.Name})
	}
	return out
}

// send sends a line under key, once per connection. The holder keeps a key
// from being sent twice ever.
func (d *driver) send(key string, line []byte, err error) {
	if _, sent := d.conv.sent[key]; sent || d.inflight[key] {
		return
	}
	if err == nil {
		err = d.conn.Send(key, line)
	}
	if err != nil {
		// Losing the connection is seen by the reader, which attaches
		// again; the end of the session, by the log.
		d.log.warn("sending to the agent", err)
		return
	}
	d.inflight[key] = true
}

func (d *driver) request(key, method string, params any) {
	line, err := acp.Request(key, method, params)
	d.send(key, line, err)
}

func (d *driver) respond(key string, rawID json.RawMessage, result any) {
	line, err := acp.Response(rawID, result)
	d.send(key, line, err)
}

// step does whatever is due. It reports that the driver is finished.
func (d *driver) step(ctx context.Context) (over bool) {
	if d.conv.ended != nil {
		d.died(ctx)
		return true
	}
	var sess task.Session
	if d.setup.sessionID != 0 {
		var err error
		sess, err = d.h.store.GetSession(ctx, d.setup.sessionID)
		if errors.Is(err, task.ErrSessionNotFound) {
			d.remove(ctx)
			return true
		}
		if err != nil {
			d.log.error("reading the session", err)
			return false
		}
		if sess.Holder != d.name() {
			d.remove(ctx)
			return true
		}
		// Stopped before it was ready: there is nothing to recap. One the
		// log shows was ready is read back as ready first.
		if _, wasReady := d.conv.reply[keyMode]; sess.Ending && !d.isReady && !wasReady {
			d.end(ctx)
			return true
		}
	}
	for rpcID, rawID := range d.conv.unsupported {
		line, err := acp.ErrorResponse(rawID, acp.CodeMethodNotFound, "tend does not do this")
		d.send(keyRefused+rpcID, line, err)
	}
	if !d.isReady {
		ready, err := d.handshake(ctx, sess)
		if err != nil {
			d.fail(ctx, err)
			return true
		}
		if !ready {
			if time.Since(d.readySince) < d.h.answerTimeout {
				return false
			}
			d.fail(ctx, unavailable("%s did not get ready in %s%s",
				d.setup.agent.Title(), d.h.answerTimeout, said(d.holder.Stderr())))
			return true
		}
		if err := d.announce(ctx, sess); err != nil {
			return d.saveFailed(ctx, err)
		}
		sess, err = d.h.store.GetSession(ctx, d.setup.sessionID)
		if err != nil {
			return d.saveFailed(ctx, err)
		}
	}
	if err := d.answer(ctx); err != nil {
		d.log.error("answering the agent", err)
		return false
	}
	// What is left running is stopped when asked, and when the session is.
	if sess.Ending {
		d.stopBackground(sess, "end")
	}
	for _, key := range d.stopAsked {
		d.stopBackground(sess, key)
	}
	d.stopAsked = nil
	if over := d.holdBack(ctx, sess); over {
		return true
	}
	// A change under way holds back a prompt, never an interrupt or a stop.
	if d.changing != nil {
		switch {
		case sess.Ending:
			d.changing.done <- wire.Errorf(api.ErrEnded, "the session is stopping")
			d.changing = nil
		case time.Since(d.changeSince) >= d.h.answerTimeout:
			d.fail(ctx, unavailable("the agent did not answer a change of options, so the session was stopped"))
			return true
		default:
			if err := d.change(ctx); err != nil {
				d.fail(ctx, err)
				return true
			}
		}
	}
	prompt, open, err := d.h.store.OpenPrompt(ctx, d.setup.sessionID)
	if err != nil {
		d.log.error("reading the prompt", err)
		return false
	}
	switch turn := d.conv.turn; {
	case d.conv.recapping():
		if d.recapSince.IsZero() {
			d.recapSince = time.Now()
		}
		if time.Since(d.recapSince) < d.h.recapTimeout {
			return false
		}
		// Given up on: it may not answer a cancel either.
		d.conv.turn = ""
		return d.close(ctx, sess)
	case turn != "":
		id, _ := promptID(turn)
		if sess.Ending || !open || prompt.ID != id || prompt.Cancel {
			d.cancelTurn(ctx, turn)
		}
		if !sess.Ending {
			return false
		}
		if d.stopSince.IsZero() {
			d.stopSince = time.Now()
		}
		if time.Since(d.stopSince) < d.h.stopTimeout {
			return false
		}
		d.end(ctx) // it ignored the interrupt; there is no recap to be had
		return true
	}
	d.recapSince = time.Time{}
	// An agent with something left running is not idle: letting go of it
	// would kill that.
	idle := !open && d.changing == nil && len(d.conv.permissions) == 0 && len(d.conv.background) == 0 &&
		time.Since(d.active) >= d.h.idleAfter
	switch {
	case sess.Ending || idle:
		key := keyRecap + d.conv.lastPrompt
		if _, sent := d.conv.sent[key]; !sent && sess.Unrecapped {
			d.recapSince = time.Now()
			d.request(key, acp.MethodPrompt, acp.PromptParams{
				SessionID: sess.ExternalID, Prompt: []acp.Content{acp.Text(agent.RecapPrompt(""))},
			})
			return false
		}
		if d.inflight[key] && sess.Unrecapped {
			return false // not in the log yet
		}
		return d.close(ctx, sess)
	case open && d.changing == nil && prompt.State == task.PromptQueued:
		d.request(keyPrompt+strconv.FormatInt(prompt.ID, 10), acp.MethodPrompt, acp.PromptParams{
			SessionID: sess.ExternalID, Prompt: []acp.Content{acp.Text(prompt.Text)},
		})
	}
	return false
}

// handshake takes the session up to the point where a prompt may be sent:
// the agent initialized, its session made or resumed, and the model and
// mode confirmed. An error stops the session before it gets a prompt.
func (d *driver) handshake(ctx context.Context, sess task.Session) (ready bool, err error) {
	for _, key := range []string{keyInit, keyNew, keyResume, keyModel, keyMode} {
		if rep, ok := d.conv.reply[key]; ok && rep.err != nil {
			d.refused = key == keyResume && rep.err.Code != acp.CodeAuthRequired
			return false, d.explain(rep.err)
		}
	}
	if _, ok := d.conv.reply[keyInit]; !ok {
		d.request(keyInit, acp.MethodInitialize, acp.Initialize())
		return false, nil
	}
	// A session that never had a prompt cannot be resumed: its agent
	// kept nothing of it.
	open, method := keyNew, acp.MethodNew
	if sess.Prompted {
		open, method = keyResume, acp.MethodResume
	}
	// Whichever was sent stands: a prompt taken since changes nothing.
	if _, ok := d.conv.sent[keyNew]; ok {
		open = keyNew
	}
	if _, ok := d.conv.sent[keyResume]; ok {
		open = keyResume
	}
	if _, ok := d.conv.reply[open]; !ok {
		if _, sent := d.conv.sent[open]; sent || d.inflight[open] {
			return false, nil
		}
		params := d.h.setupParams(ctx, d.setup)
		if open == keyResume {
			params.SessionID = sess.ExternalID
		}
		d.request(open, method, params)
		return false, nil
	}
	if d.conv.signedOut {
		return false, unavailable("%s", d.setup.agent.SignIn())
	}
	result, ok := d.conv.setupResult(open)
	if !ok {
		return false, unavailable("the agent's answer to %s could not be read", method)
	}
	if d.externalID(open, result, sess) == "" {
		return false, unavailable("the agent gave no session id")
	}
	for _, option := range []struct{ key, id, want string }{
		{keyModel, acp.OptionModel, firstOf(d.setup.model, sess.Model)},
		{keyMode, acp.OptionMode, firstOf(d.setup.mode, sess.Mode, d.defaultMode())},
	} {
		if _, ok := d.conv.reply[option.key]; ok {
			if !d.conv.confirmed(option.key, option.id) {
				return false, unavailable("the agent did not confirm %s %q, so the session was stopped before any prompt",
					option.id, d.conv.sent[option.key])
			}
			continue
		}
		if option.key == keyModel && d.createdWith(option.want) {
			continue
		}
		have, listed := d.conv.config[option.id]
		if !listed {
			return false, unavailable("the agent has no %s setting, so the session was stopped before any prompt", option.id)
		}
		want := option.want
		if want == "" {
			want = have.CurrentValue
			// A step that says nothing keeps what the user's own settings
			// give, as `claude -p` did.
			if have.Has("default") && d.setup.step == nil {
				want = "default"
			}
		}
		d.request(option.key, acp.MethodSetConfig, acp.SetConfigParams{
			SessionID: d.externalID(open, result, sess), ConfigID: option.id, Value: want,
		})
		return false, nil
	}
	return true, nil
}

// createdModel is the model a session was made with (stepParams), "" when
// its model is set afterwards. Claude's adapter answers a config option with
// its own name for a model, so a full id could not be confirmed there.
func (d *driver) createdModel() string {
	if d.setup.step == nil || d.setup.agent.Name() != workflow.AgentClaude {
		return ""
	}
	return d.setup.step.Model
}

// createdWith reports whether the model wanted, the first of those given, is
// the one the session was made with.
func (d *driver) createdWith(want ...string) bool {
	created := d.createdModel()
	return created != "" && firstOf(want...) == created
}

// model is the session's model: the one it was made with, until another is
// set, else what the agent says it is.
func (d *driver) model() string {
	if created := d.createdModel(); created != "" && !d.conv.modelSet() {
		return created
	}
	return d.conv.config[acp.OptionModel].CurrentValue
}

// defaultMode is the mode of a session that asked for none.
func (d *driver) defaultMode() string {
	if d.setup.step != nil {
		return ""
	}
	return d.setup.agent.DefaultMode()
}

// externalID is the agent's id for the session: the one it made, or the
// one resumed.
func (d *driver) externalID(open string, result acp.SetupResult, sess task.Session) string {
	if open == keyResume {
		return sess.ExternalID
	}
	return result.SessionID
}

// announce saves a session that has become ready, making its row if it is
// new, and tells whoever waits.
func (d *driver) announce(ctx context.Context, sess task.Session) error {
	model := d.model()
	mode := d.conv.config[acp.OptionMode].CurrentValue
	externalID := ""
	if result, ok := d.conv.setupResult(keyNew); ok {
		externalID = result.SessionID
	}
	d.isReady = true
	if d.setup.sessionID == 0 {
		made, err := d.setup.create(context.WithoutCancel(ctx), externalID, model, mode, d.conv.next)
		if err != nil {
			d.isReady = false
			return err
		}
		d.setup.sessionID, d.offset = made.ID, d.conv.next
		d.saveWaiting(ctx)
	} else {
		u := task.SessionUpdate{
			Offset: max(d.conv.next, d.offset), Status: d.status(), Model: model, Mode: mode, ExternalID: externalID,
		}
		if err := d.h.store.ApplySessionUpdate(context.WithoutCancel(ctx), sess.ID, d.name(), u); err != nil {
			return err
		}
	}
	d.settle(nil)
	d.h.changed()
	return nil
}

// answer sends the agent what it waits for: answered permissions, and a
// refusal of anything else it asked.
func (d *driver) answer(ctx context.Context) error {
	for rpcID, p := range d.conv.permissions {
		key := keyAnswer + rpcID
		if d.inflight[key] {
			continue
		}
		if d.conv.recapping() {
			d.respond(key, p.rawID, acp.Cancelled())
			continue
		}
		row, ok, err := d.h.store.PermissionByRPC(ctx, d.name(), rpcID)
		if err != nil {
			return err
		}
		switch {
		case !ok:
			// Recorded as it was read; missing only if it was read before
			// the row of a new session was made, which cannot be.
		case row.Answer == task.PermissionCancelled:
			d.respond(key, p.rawID, acp.Cancelled())
		case row.Answer != "":
			d.respond(key, p.rawID, acp.Selected(row.Answer))
		}
	}
	return nil
}

// stopBackground asks the agent to stop what it has left running. asked
// sets one asking apart from another, so that a stop can be tried again.
func (d *driver) stopBackground(sess task.Session, asked string) {
	for id, t := range d.conv.background {
		if t.canStop {
			d.request(keyStopBg+asked+":"+id, acp.MethodStopTask,
				acp.StopTaskParams{SessionID: sess.ExternalID, AsyncTaskID: id})
		}
	}
}

// holdBack stops what a step's agent does by itself while its run is paused
// or cancelled: a command that ended just before may wake it at any time
// after. It is asked of the database, so a later daemon does it too. An
// agent that will not stop is ended.
func (d *driver) holdBack(ctx context.Context, sess task.Session) (over bool) {
	if len(d.conv.background) == 0 || !d.unwanted(ctx, sess) {
		d.heldSince = time.Time{}
		return false
	}
	if d.heldSince.IsZero() {
		d.heldSince = time.Now()
		d.cutStep(ctx)
	}
	if time.Since(d.heldSince) >= d.h.stopTimeout {
		d.end(ctx)
		return true
	}
	d.stopBackground(sess, "held"+strconv.FormatInt(d.heldSince.UnixNano(), 36))
	return false
}

// unwanted reports whether the agent was last prompted by a run that is now
// paused or cancelled. Someone who took the step over has prompted it since.
func (d *driver) unwanted(ctx context.Context, sess task.Session) bool {
	if d.setup.step == nil {
		return false
	}
	run, err := d.h.store.GetRun(ctx, d.setup.step.RunID)
	if err != nil || run.State != workflow.RunPaused && run.State != workflow.RunCancelled {
		return false
	}
	prompts, err := d.h.store.SessionPrompts(ctx, sess.ID)
	if err != nil {
		return false
	}
	for _, p := range prompts {
		if strconv.FormatInt(p.ID, 10) == d.conv.lastPrompt {
			return strings.HasPrefix(p.RequestID, runnerPrompt)
		}
	}
	return false
}

// cancelTurn interrupts the agent, and withdraws what it waits on.
func (d *driver) cancelTurn(ctx context.Context, turn string) {
	sess, err := d.h.store.GetSession(ctx, d.setup.sessionID)
	if err != nil {
		return
	}
	line, lineErr := acp.Notification(acp.MethodCancel, acp.CancelParams{SessionID: sess.ExternalID})
	d.send(keyCancel+turn, line, lineErr)
	if len(d.conv.permissions) == 0 {
		return
	}
	u := task.SessionUpdate{Offset: max(d.conv.next, d.offset), CancelPermissions: true}
	if err := d.h.store.ApplySessionUpdate(context.WithoutCancel(ctx), sess.ID, d.name(), u); err != nil {
		d.log.error("cancelling permission requests", err)
		return
	}
	for rpcID, p := range d.conv.permissions {
		d.respond(keyAnswer+rpcID, p.rawID, acp.Cancelled())
	}
}

// change carries a change of options forward, answering whoever asked once
// it is over. An error stops the session, whose mode is then unknown.
func (d *driver) change(ctx context.Context) error {
	c := d.changing
	finish := func(err error) error {
		c.done <- err
		d.changing = nil
		return nil
	}
	sess, err := d.h.store.GetSession(ctx, d.setup.sessionID)
	if err != nil {
		return finish(err)
	}
	save := func() error {
		return d.h.store.ApplySessionUpdate(context.WithoutCancel(ctx), sess.ID, d.name(), task.SessionUpdate{
			Offset: max(d.conv.next, d.offset),
			Model:  d.model(),
			Mode:   d.conv.config[acp.OptionMode].CurrentValue,
		})
	}
	// Both are sent, so that both are confirmed again.
	for _, option := range []struct{ suffix, id, want, have string }{
		{":model", acp.OptionModel, c.model, sess.Model},
		{":mode", acp.OptionMode, c.mode, sess.Mode},
	} {
		key := keyOption + c.key + option.suffix
		if rep, ok := d.conv.reply[key]; ok {
			if rep.err != nil {
				// Refused: nothing changed by it, but the model may have
				// been changed before the mode was refused.
				if err := save(); err != nil {
					return finish(err)
				}
				return finish(wire.Errorf(api.ErrInvalid, "the agent refused %s %q: %s", option.id, d.conv.sent[key], rep.err.Message))
			}
			if !d.conv.confirmed(key, option.id) {
				err := unavailable("the agent did not confirm %s %q, so the session was stopped", option.id, d.conv.sent[key])
				_ = finish(err)
				return err
			}
			continue
		}
		if option.id == acp.OptionModel && d.createdWith(option.want, option.have) && !d.conv.modelSet() {
			continue
		}
		d.request(key, acp.MethodSetConfig, acp.SetConfigParams{
			SessionID: sess.ExternalID, ConfigID: option.id, Value: firstOf(option.want, option.have),
		})
		return nil
	}
	return finish(save())
}

// close ends a session asked to stop, or lets go of an idle one.
func (d *driver) close(ctx context.Context, sess task.Session) (over bool) {
	if sess.Ending {
		d.end(ctx)
		return true
	}
	ctx = context.WithoutCancel(ctx)
	closed, err := d.h.store.CloseIdleSession(ctx, sess.ID, d.name())
	if err != nil {
		d.log.error("closing an idle session", err)
		return false
	}
	if !closed {
		d.active = time.Now() // something arrived for it
		return false
	}
	d.remove(ctx)
	return true
}

func (d *driver) end(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	if _, err := d.h.store.ReleaseSession(ctx, d.setup.sessionID, d.name(), task.SessionEnded, ""); err != nil {
		d.log.error("ending a session", err)
		return
	}
	d.settle(wire.Errorf(api.ErrEnded, "the session was stopped"))
	d.remove(ctx)
}

// fail stops a session that cannot go on, saying why.
func (d *driver) fail(ctx context.Context, cause error) {
	if ctx.Err() != nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	var wireErr *wire.Error
	if !errors.As(cause, &wireErr) {
		cause = unavailable("%v", cause)
	}
	d.cause = cause
	d.log.warn("stopping a session", cause)
	if d.setup.sessionID != 0 {
		d.cutStep(ctx)
		if _, err := d.h.store.ReleaseSession(ctx, d.setup.sessionID, d.name(), task.SessionEnded, cause.Error()); err != nil {
			d.log.error("ending a session", err)
			return
		}
	}
	// Gone before whoever waits is told, so that trying again starts anew.
	d.remove(ctx)
	d.settle(cause)
}

// cutStep marks the prompt of a step cut short when its agent goes with work
// left running: it was answered, but the step was waiting for the rest.
func (d *driver) cutStep(ctx context.Context) {
	if d.setup.step == nil || d.conv.turn != "" || len(d.conv.background) == 0 {
		return
	}
	id, err := strconv.ParseInt(d.conv.lastPrompt, 10, 64)
	if err != nil {
		return
	}
	// One that has handed off is done all the same.
	if sr, err := d.h.store.GetStepRun(ctx, d.setup.step.ID); err != nil || sr.Finished() {
		return
	}
	if err := d.h.store.CutPrompt(ctx, id); err != nil {
		d.log.error("marking a step's turn as cut short", err)
	}
}

// died is a holder that ended without being asked to by tend.
func (d *driver) died(ctx context.Context) {
	end := d.conv.ended
	why := "the agent stopped"
	switch end.Reason {
	case holder.ReasonExited:
		why = "the agent exited"
	case holder.ReasonDiskFull:
		why = "the disk is full"
	case holder.ReasonHolderDied:
		why = "the process keeping the agent stopped"
	case holder.ReasonStartFailed:
		why = "the agent could not be started"
	}
	if end.Detail != "" {
		why += ": " + end.Detail
	}
	if !d.isReady {
		why += said(d.holder.Stderr())
	}
	if d.conv.turn != "" {
		why += " (partway through a reply)"
	}
	d.fail(ctx, unavailable("%s", why))
}

// remove saves what is left of the holder's log, then stops the holder and
// deletes the log.
func (d *driver) remove(ctx context.Context) {
	if d.conn != nil {
		_ = d.conn.Close()
	}
	if err := d.h.removeHolder(ctx, d.holder); err != nil {
		d.log.error("removing a holder", err)
	}
}

// explain is an agent's error with what to do about it.
func (d *driver) explain(e *acp.Error) error {
	if e.Code == acp.CodeAuthRequired {
		return unavailable("%s", d.setup.agent.SignIn())
	}
	message := e.Message
	if len(e.Data) > 0 && len(e.Data) < 500 {
		message += " " + string(e.Data)
	}
	if e.Code == acp.CodeInvalidParams {
		return wire.Errorf(api.ErrInvalid, "%s refused it, so the session was stopped before any prompt: %s",
			d.setup.agent.Title(), message)
	}
	return unavailable("%s: %s", d.setup.agent.Title(), message)
}

func unavailable(format string, a ...any) error {
	return wire.Errorf(api.ErrAgentUnavailable, format, a...)
}

// said is what to add to a message of what the agent wrote last.
func said(stderr string) string {
	if line := tail(stderr); line != "" {
		return ": " + line
	}
	return ""
}

// tail is the last line an agent wrote to its stderr.
func tail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	last := lines[len(lines)-1]
	if len(last) > 300 {
		last = last[len(last)-300:]
	}
	return last
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
