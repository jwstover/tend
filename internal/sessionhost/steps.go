package sessionhost

// Workflow steps run as sessions (tend task #335). Steps is the runner's
// Exec: an attempt at a step is a prompt to the step run's session, and
// everything about it is in the database and the holder's log, so a daemon
// that takes over finds the attempt where it was and waits for it.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jwstover/tend/internal/acp"
	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/agent"
	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/runner"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/telemetry"
	"github.com/jwstover/tend/internal/transcript"
	"github.com/jwstover/tend/internal/usage"
	"github.com/jwstover/tend/internal/wire"
	"github.com/jwstover/tend/internal/workflow"
)

// Legacy deals with a step `claude -p` was running when this tend replaced
// the one that started it. *runner.ProcExec is the one used.
type Legacy interface {
	runner.Recoverer
	Stop(logPath string)
	Leftovers() []runner.Leftover
}

const (
	// runnerPrompt begins the request id of every prompt the runner sends.
	runnerPrompt = "wf:"
	nudgeTurn    = ":nudge"
	// stepLog begins the name a leftover step session goes by.
	stepLog = "session:"

	awaitTick = 200 * time.Millisecond
	// maxBackground bounds how long a step whose turn is over is left with
	// something running and no sign from its agent. Claude lets a command run
	// for two hours, and wakes when it ends.
	maxBackground = 3 * time.Hour
)

// errNoConversation says a step has nothing to resume, so it is started over.
var errNoConversation = errors.New("there is no conversation to resume")

// Steps runs workflow steps as sessions of a host.
type Steps struct{ h *Host }

// Steps is the host as the runner's Exec.
func (h *Host) Steps() Steps { return Steps{h} }

// Check reports whether steps can run at all. Whether a step's agent can is
// asked when the step starts.
func (Steps) Check() error { return nil }

// Run gives the step's session req.Prompt and waits for the turn to end.
// Without req.Resume it is a new session.
func (s Steps) Run(ctx context.Context, req runner.StepExec) (agent.HeadlessResult, error) {
	res, err := s.run(ctx, req)
	if err := s.stopping(ctx); err != nil {
		return agent.HeadlessResult{}, err
	}
	return res, err
}

// stopping is the end of ctx once the host has stopped. Its sessions stop
// answering a moment before the runner is told of it, which says nothing
// about the step: the next daemon picks it up.
func (s Steps) stopping(ctx context.Context) error {
	if s.h.ctx.Err() == nil {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s Steps) run(ctx context.Context, req runner.StepExec) (agent.HeadlessResult, error) {
	var none agent.HeadlessResult
	bg := context.WithoutCancel(ctx)
	sr := req.StepRun
	name := workflow.AgentOrDefault(sr.Agent)
	a, ok := s.h.agents[name]
	if !ok {
		return none, cannot("this tend cannot run the agent %q", name)
	}
	turn := ":turn"
	if req.Nudged {
		turn = nudgeTurn
	}
	reqID := runnerPrompt + idText(sr.ID) + ":" + strconv.FormatInt(time.Now().UnixNano(), 36) + turn

	var (
		sessionID int64
		err       error
	)
	if req.Resume {
		sessionID, reqID, err = s.resume(ctx, req, name, reqID)
		if err != nil && !errors.Is(err, errNoConversation) && !errors.Is(err, runner.ErrCannotRun) && ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", runner.ErrCannotRun, err)
		}
	} else {
		sessionID, err = s.start(bg, req, a, reqID)
	}
	if err != nil {
		return none, err
	}
	p, err := s.await(ctx, sessionID, sr.ID, reqID)
	if err != nil {
		return none, err
	}
	res, ok := headless(p)
	if !ok {
		sess, err := s.h.store.GetSession(bg, sessionID)
		why := "the step's session stopped before it answered"
		if err == nil && sess.Error != "" {
			why = sess.Error
		}
		return none, cannot("%s", why)
	}
	return res, nil
}

// cannot is a failure that starting the step over would not mend.
func cannot(format string, a ...any) error {
	return fmt.Errorf("%w: %s", runner.ErrCannotRun, fmt.Sprintf(format, a...))
}

// start makes the session of a step run and queues its first prompt, ending
// any the step run had.
func (s Steps) start(ctx context.Context, req runner.StepExec, a acpagent.Agent, reqID string) (int64, error) {
	sr := req.StepRun
	if err := s.Release(ctx, sr); err != nil {
		return 0, cannot("ending the step's earlier session: %v", err)
	}
	step, err := s.h.store.GetStep(ctx, sr.StepID)
	if err != nil {
		return 0, err
	}
	t, err := s.h.store.GetTask(ctx, req.TaskID)
	if err != nil {
		return 0, err
	}
	if err := checkDir(req.Run.Cwd); err != nil {
		return 0, cannot("%v", err)
	}
	key := requestKey("wf-", "", reqID)
	hd, err := s.h.startHolder(ctx, a.Command, key, req.Run.Cwd, s.h.stepEnv(sr.ID)...)
	if err != nil {
		return 0, cannot("%v", err)
	}
	d := s.h.drive(hd, setup{
		agent: a, taskID: req.TaskID, cwd: req.Run.Cwd, model: sr.Model, mode: sr.PermissionMode, step: &sr,
		create: func(ctx context.Context, externalID, model, mode string, offset int64) (task.Session, error) {
			return s.h.store.CreateAgentSession(ctx, task.Session{
				TaskID: req.TaskID, ExternalID: externalID, Cwd: req.Run.Cwd, Label: step.Name + " — " + t.Title,
				Agent: a.Name(), Model: model, Mode: mode, Holder: key, LogOffset: offset,
				Status: task.SessionIdle, StepRunID: &sr.ID,
			}, key, &task.SessionPrompt{RequestID: reqID, Text: req.Prompt})
		},
	})
	if err := wait(ctx, d); err != nil {
		return 0, cannot("%v", err)
	}
	d.poke()
	sess, ok, err := s.h.store.SessionByStartRequest(ctx, key)
	if err != nil || !ok {
		return 0, errors.Join(err, errors.New("the step's session is not there"))
	}
	return sess.ID, nil
}

// resume queues the prompt for the step run's session, returning the request
// id to wait for: reqID, or that of a prompt the runner already has there.
// An error that does not wrap runner.ErrCannotRun says there is no
// conversation to go on with.
func (s Steps) resume(ctx context.Context, req runner.StepExec, agentName, reqID string) (int64, string, error) {
	bg := context.WithoutCancel(ctx)
	sr := req.StepRun
	sess, ok, err := s.session(bg, sr)
	if err != nil {
		return 0, "", err
	}
	if ok && sess.Agent == "" {
		if sess, err = s.adopt(bg, sess, sr); err != nil {
			return 0, "", err
		}
	}
	switch {
	case !ok:
		return 0, "", errNoConversation
	case sess.Agent != agentName:
		return 0, "", fmt.Errorf("%w: the step now runs on %s, and its conversation is %s's", errNoConversation, agentName, sess.Agent)
	case !sess.Prompted && sess.Holder == "":
		return 0, "", fmt.Errorf("%w: the agent never took its prompt", errNoConversation)
	}
	tick := time.NewTicker(awaitTick)
	defer tick.Stop()
	for ctx.Err() == nil {
		id, done, err := s.queue(bg, sess.ID, sr, req.Prompt, reqID)
		if err != nil || done {
			return sess.ID, id, err
		}
		// Someone who took the step over is being answered, or the session
		// is stopping.
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	return 0, "", ctx.Err()
}

// queue is one try at queuing the runner's prompt; done is false while the
// session cannot take it.
func (s Steps) queue(ctx context.Context, sessionID int64, sr workflow.StepRun, text, reqID string) (id string, done bool, err error) {
	defer s.h.lock(sessionID)()
	sess, err := s.h.store.GetSession(ctx, sessionID)
	if err != nil {
		return "", false, err
	}
	if sess.Ending {
		s.h.attachHeld(ctx, sess)
		return "", false, nil
	}
	open, ok, err := s.h.store.OpenPrompt(ctx, sessionID)
	if err != nil {
		return "", false, err
	}
	if ok {
		if !strings.HasPrefix(open.RequestID, runnerPrompt) {
			s.h.attachHeld(ctx, sess)
			return "", false, nil
		}
		s.h.attachHeld(ctx, sess)
		return open.RequestID, true, nil
	}
	// An agent started for it gets what the step run says now, which a retry
	// may have changed.
	if err := s.h.store.SetStepSessionOptions(ctx, sessionID, sr.Model, sr.PermissionMode); err != nil {
		return "", false, err
	}
	d, err := s.h.ensure(ctx, sessionID, requestKey("wf-", "", reqID))
	if err != nil {
		if d != nil && d.refused {
			return "", false, fmt.Errorf("%w: the agent would not resume it: %v", errNoConversation, err)
		}
		return "", false, cannot("%v", err)
	}
	err = s.h.store.QueuePrompt(ctx, task.SessionPrompt{SessionID: sessionID, RequestID: reqID, Text: text}, d.name())
	switch {
	case errors.Is(err, task.ErrSessionChanged):
		<-d.gone
		return "", false, nil
	case errors.Is(err, task.ErrPromptBusy):
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	d.poke()
	return reqID, true, nil
}

// session is the one that holds the step run's conversation.
func (s Steps) session(ctx context.Context, sr workflow.StepRun) (task.Session, bool, error) {
	sessions, err := s.h.store.StepRunSessions(ctx, sr.ID)
	if err != nil {
		return task.Session{}, false, err
	}
	for i := len(sessions) - 1; i >= 0; i-- {
		if sr.SessionExternalID != "" && sessions[i].ExternalID == sr.SessionExternalID {
			return sessions[i], true, nil
		}
	}
	return task.Session{}, false, nil
}

// adopt takes over a session `claude -p` ran.
func (s Steps) adopt(ctx context.Context, sess task.Session, sr workflow.StepRun) (task.Session, error) {
	ok, err := s.h.store.AdoptStepSession(ctx, sess.ID)
	if err != nil {
		return sess, err
	}
	if !ok {
		return sess, cannot("session %d cannot be taken over", sess.ID)
	}
	return s.h.store.GetSession(ctx, sess.ID)
}

// await waits for the turn the prompt reqID asked for to be over, and for
// what the agent left running, unless the step has handed off.
func (s Steps) await(ctx context.Context, sessionID, stepRunID int64, reqID string) (task.SessionPrompt, error) {
	bg := context.WithoutCancel(ctx)
	tick := time.NewTicker(awaitTick)
	defer tick.Stop()
	var overSince time.Time
	for {
		p, ok, err := s.h.store.PromptByRequest(bg, "", reqID)
		if err != nil {
			return p, err
		}
		if !ok {
			return p, cannot("the step's session was deleted")
		}
		sess, err := s.h.store.GetSession(bg, sessionID)
		if err != nil {
			return p, err
		}
		open := p.State == task.PromptQueued || p.State == task.PromptTaken
		var d *driver
		if sess.Holder != "" {
			if d = s.h.driverOf(sess.Holder); d == nil {
				unlock := s.h.lock(sessionID)
				s.h.attachHeld(bg, sess)
				unlock()
				d = s.h.driverOf(sess.Holder)
			}
		}
		if !open {
			if overSince.IsZero() {
				overSince = time.Now()
			}
			sr, err := s.h.store.GetStepRun(bg, stepRunID)
			if err != nil {
				return p, err
			}
			if d == nil {
				return p, nil
			}
			if a := d.after.Load(); a != nil && a.over(sr.Finished(), overSince, s.h.backgroundSettle) {
				if a.own != nil && p.Result != nil && p.Result.StopReason != acp.StopCancelled {
					own := *a.own
					own.Denials += p.Result.Denials
					p.Result = &own
				}
				return p, nil
			}
		}
		select {
		case <-ctx.Done():
			if !errors.Is(context.Cause(ctx), runner.ErrDetach) {
				s.interrupt(bg, sessionID, reqID)
				s.stopBackground(bg, sessionID, p)
			}
			return p, ctx.Err()
		case <-tick.C:
		}
	}
}

// over reports whether a step whose prompt was answered at since has nothing
// more to come. A turn the agent takes by itself is never cut short, even
// once the step has handed off in it.
// settle is what the agent gets to wake after a background command ends.
func (a *afterTurn) over(finished bool, since time.Time, settle time.Duration) bool {
	switch {
	case a.working:
		return false
	case finished:
		return true
	case a.running > 0:
		if a.changed.After(since) {
			since = a.changed
		}
		return time.Since(since) > maxBackground
	}
	return time.Since(a.changed) > settle
}

// stopBackground stops what the agent has left running, and the turn it is
// taking by itself, keeping the session. One that will not stop is ended.
// p, the prompt it was all for, is then not done, so that the step is gone
// on with when its run is. Nor is it when the agent may yet wake for a
// command that has just ended: the driver then stops that (holdBack).
func (s Steps) stopBackground(ctx context.Context, sessionID int64, p task.SessionPrompt) {
	sess, err := s.h.store.GetSession(ctx, sessionID)
	if err != nil || sess.Holder == "" {
		return
	}
	d := s.h.driverOf(sess.Holder)
	if d == nil {
		return
	}
	quiet := func() bool { a := d.after.Load(); return a != nil && a.running == 0 }
	wakes := func() bool { a := d.after.Load(); return time.Since(a.changed) <= s.h.backgroundSettle }
	if quiet() && !wakes() {
		return
	}
	if err := s.h.store.CutPrompt(ctx, p.ID); err != nil {
		s.h.log.Error("marking a step's turn as cut short", "session", sessionID, "err", err)
	}
	for until := time.Now().Add(s.h.stopTimeout); time.Now().Before(until); time.Sleep(awaitTick) {
		if quiet() {
			return
		}
		// Asked again each time: a command that ends may start a turn.
		select {
		case d.stops <- "pause" + strconv.FormatInt(time.Now().UnixNano(), 36):
		case <-d.gone:
			return
		case <-time.After(awaitTick):
		}
	}
	if err := s.end(ctx, sessionID); err != nil {
		s.h.log.Error("stopping what a step left running", "session", sessionID, "err", err)
	}
}

// interrupt stops the turn of the prompt reqID, keeping the session, and
// waits for it to be over.
func (s Steps) interrupt(ctx context.Context, sessionID int64, reqID string) {
	p, ok, err := s.h.store.PromptByRequest(ctx, "", reqID)
	if err != nil || !ok || (p.State != task.PromptQueued && p.State != task.PromptTaken) {
		return
	}
	if err := s.h.store.InterruptSession(ctx, sessionID); err != nil {
		s.h.log.Error("interrupting a step", "session", sessionID, "err", err)
		return
	}
	for until := time.Now().Add(s.h.stopTimeout); time.Now().Before(until); time.Sleep(awaitTick) {
		s.h.kickAll()
		p, ok, err := s.h.store.PromptByRequest(ctx, "", reqID)
		if err != nil || !ok || (p.State != task.PromptQueued && p.State != task.PromptTaken) {
			return
		}
	}
	// It ignored the interrupt.
	if err := s.end(ctx, sessionID); err != nil {
		s.h.log.Error("stopping a step", "session", sessionID, "err", err)
	}
}

// headless is a turn's end in the words of the runner; false for one cut off
// before the agent answered.
func headless(p task.SessionPrompt) (agent.HeadlessResult, bool) {
	r := p.Result
	if r == nil || r.StopReason == acp.StopCancelled {
		return agent.HeadlessResult{}, false
	}
	out := agent.HeadlessResult{Found: true, Text: r.Text, PermissionDenials: r.Denials}
	switch {
	case r.Error != "":
		out.IsError, out.Subtype, out.Text = true, "error", r.Error
	case r.StopReason != acp.StopEndTurn:
		out.IsError, out.Subtype = true, r.StopReason
	}
	if r.UsageLimit != nil {
		out.RateLimit = agent.RateLimit{Status: agent.RateLimitRejected, ResetsAt: r.UsageLimit.ResetsAt}
	}
	return out, true
}

// Recover waits out, or reads, the runner's last turn at the step run.
func (s Steps) Recover(ctx context.Context, req runner.StepExec) (runner.Recovery, error) {
	got, err := s.recover(ctx, req)
	if err := s.stopping(ctx); err != nil {
		return runner.Recovery{}, err
	}
	return got, err
}

func (s Steps) recover(ctx context.Context, req runner.StepExec) (runner.Recovery, error) {
	var none runner.Recovery
	bg := context.WithoutCancel(ctx)
	sess, ok, err := s.session(bg, req.StepRun)
	if err != nil {
		return none, err
	}
	if ok && sess.Agent == "" && s.h.legacy != nil {
		return s.h.legacy.Recover(ctx, req)
	}
	if !ok || sess.Agent == "" {
		return none, nil
	}
	prompts, err := s.h.store.SessionPrompts(bg, sess.ID)
	if err != nil {
		return none, err
	}
	reqID := ""
	for _, p := range prompts {
		if strings.HasPrefix(p.RequestID, runnerPrompt) {
			reqID = p.RequestID
		}
	}
	if reqID == "" {
		return none, nil
	}
	p, err := s.await(ctx, sess.ID, req.StepRun.ID, reqID)
	if err != nil {
		return none, err
	}
	out := runner.Recovery{Nudged: strings.HasSuffix(reqID, nudgeTurn)}
	out.Result, out.Found = headless(p)
	return out, nil
}

// Release ends the step run's sessions, saving their conversations. They can
// be resumed.
func (s Steps) Release(ctx context.Context, sr workflow.StepRun) error {
	ctx = context.WithoutCancel(ctx)
	sessions, err := s.h.store.StepRunSessions(ctx, sr.ID)
	if err != nil {
		return err
	}
	for _, sess := range sessions {
		if sess.Agent != "" && (sess.Holder != "" || sess.Status != task.SessionEnded) {
			if err := s.end(ctx, sess.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// end stops a session and waits for its agent to be gone.
func (s Steps) end(ctx context.Context, sessionID int64) error {
	unlock := s.h.lock(sessionID)
	err := s.h.store.EndSession(ctx, sessionID)
	var d *driver
	if err == nil {
		var sess task.Session
		if sess, err = s.h.store.GetSession(ctx, sessionID); err == nil && sess.Holder != "" {
			s.h.attachHeld(ctx, sess)
			d = s.h.driverOf(sess.Holder)
		}
	}
	unlock()
	if d == nil {
		return err
	}
	d.poke()
	select {
	case <-d.gone:
		return nil
	case <-time.After(s.h.stopTimeout + s.h.answerTimeout):
		return fmt.Errorf("session %d did not stop", sessionID)
	}
}

// Usage is the tokens the step run has used, from what its sessions said and
// from the log `claude -p` wrote, if it did.
func (s Steps) Usage(ctx context.Context, sr workflow.StepRun) (usage.Tokens, error) {
	transcripts, err := s.h.store.StepRunTranscripts(ctx, sr.ID)
	if err != nil {
		return usage.Tokens{}, err
	}
	sessions := make([]transcript.StepSession, 0, len(transcripts))
	for _, t := range transcripts {
		sessions = append(sessions, transcript.StepSession{Path: t.Path, ExternalID: t.ExternalID, Adopted: t.Adopted})
	}
	u, _, err := transcript.StepUsage(sr.LogPath, sessions)
	return usage.Tokens{
		Input: u.InputTokens, Output: u.OutputTokens,
		CacheCreation: u.CacheCreationTokens, CacheRead: u.CacheReadTokens,
	}, err
}

// Leftovers are the steps an earlier daemon left an agent working on.
func (s Steps) Leftovers() []runner.Leftover {
	var out []runner.Leftover
	if s.h.legacy != nil {
		out = s.h.legacy.Leftovers()
	}
	ctx := context.Background()
	held, err := s.h.store.HeldSessions(ctx)
	if err != nil {
		s.h.log.Error("looking for steps left running", "err", err)
		return out
	}
	for _, sess := range held {
		if sess.StepRunID == nil {
			continue
		}
		p, ok, err := s.h.store.OpenPrompt(ctx, sess.ID)
		if err != nil || !ok || !strings.HasPrefix(p.RequestID, runnerPrompt) {
			continue
		}
		sr, err := s.h.store.GetStepRun(ctx, *sess.StepRunID)
		if err != nil {
			continue
		}
		out = append(out, runner.Leftover{RunID: sr.RunID, StepRunID: sr.ID, LogPath: stepLog + idText(sess.ID)})
	}
	return out
}

// Stop stops a leftover step nothing wants: a paused run keeps its session.
func (s Steps) Stop(logPath string) {
	rest, ok := strings.CutPrefix(logPath, stepLog)
	if !ok {
		if s.h.legacy != nil {
			s.h.legacy.Stop(logPath)
		}
		return
	}
	ctx := context.Background()
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return
	}
	p, open, err := s.h.store.OpenPrompt(ctx, id)
	if err != nil || !open || !strings.HasPrefix(p.RequestID, runnerPrompt) {
		return // someone has taken the step over since
	}
	sess, err := s.h.store.GetSession(ctx, id)
	if err != nil || sess.StepRunID == nil {
		return
	}
	sr, err := s.h.store.GetStepRun(ctx, *sess.StepRunID)
	if err != nil {
		return
	}
	run, err := s.h.store.GetRun(ctx, sr.RunID)
	if err != nil {
		return
	}
	unlock := s.h.lock(id)
	s.h.attachHeld(ctx, sess)
	unlock()
	s.interrupt(ctx, id, p.RequestID)
	if run.State.Terminal() {
		if err := s.end(ctx, id); err != nil {
			s.h.log.Error("stopping a step", "session", id, "err", err)
		}
	}
}

// free refuses to let a client drive a step's session while its run is.
func free(ctx context.Context, s txStore, sess task.Session) error {
	if sess.StepRunID == nil {
		return nil
	}
	sr, err := s.GetStepRun(ctx, *sess.StepRunID)
	if errors.Is(err, workflow.ErrStepRunNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	run, err := s.GetRun(ctx, sr.RunID)
	if errors.Is(err, workflow.ErrRunNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if run.State == workflow.RunRunning {
		return busyRun(run.ID)
	}
	return nil
}

// stepParams make a step's session: its system prompt, its step tools, and
// for claude the advisor and its own report of each turn.
func stepParams(out *acp.Setup, s setup) {
	out.System = acp.Append(s.step.SystemPrompt)
	out.MCPServers[0].Args = append(out.MCPServers[0].Args, "--step-run-id", idText(s.step.ID))
	if s.agent.Name() != workflow.AgentClaude {
		return
	}
	code, _ := out.Meta["claudeCode"].(map[string]any)
	if code == nil {
		return
	}
	code["emitRawSDKMessages"] = []any{map[string]any{"type": "result"}}
	options, _ := code["options"].(map[string]any)
	if options == nil {
		return
	}
	// The model claude starts on, as `claude --model` took it: any alias or
	// full id.
	if s.step.Model != "" {
		options["model"] = s.step.Model
	}
	if s.step.AdvisorModel != "" {
		options["extraArgs"] = map[string]any{"advisor": s.step.AdvisorModel}
	}
}

// stepEnv is what a step's agent gets besides the daemon's environment: the
// database, so a `tend` it runs reaches this one, and where to send its
// telemetry.
func (h *Host) stepEnv(stepRunID int64) []string {
	env := []string{"TEND_DB=" + h.dbPath, "TMUX=", "TMUX_PANE="}
	if rcv := h.receiver(); rcv != nil {
		env = append(env, agent.TelemetryEndpoints{
			Logs: rcv.LogsEndpoint(stepRunID), Metrics: rcv.MetricsEndpoint(stepRunID),
		}.Env()...)
	}
	return env
}

// receiver is the host's telemetry receiver, started when first needed; nil
// with telemetry off.
func (h *Host) receiver() *telemetry.Receiver {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rcv == nil && h.telemetry && h.ctx.Err() == nil {
		rcv, err := telemetry.Listen(func(stepRunID int64, evs []telemetry.Event) error {
			out := make([]workflow.StepEvent, 0, len(evs))
			for _, ev := range evs {
				out = append(out, runner.StepEvent(stepRunID, ev))
			}
			err := h.store.AddStepRunEvents(context.Background(), stepRunID, out)
			if err != nil {
				h.log.Warn("telemetry dropped", "step_run", stepRunID, "err", err)
			}
			return err
		})
		if err != nil {
			h.log.Warn("telemetry off", "err", err)
			h.telemetry = false
			return nil
		}
		h.rcv = rcv
	}
	return h.rcv
}

func (h *Host) closeReceiver() {
	h.mu.Lock()
	rcv := h.rcv
	h.rcv, h.telemetry = nil, false
	h.mu.Unlock()
	if rcv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = rcv.Close(ctx)
}

// withEnv is env with set replacing what it has of the same names.
func withEnv(env, set []string) []string {
	if len(set) == 0 {
		return env
	}
	if env == nil { // the daemon's own
		env = os.Environ()
	}
	replaced := map[string]bool{}
	for _, kv := range set {
		name, _, _ := strings.Cut(kv, "=")
		replaced[name] = true
	}
	out := make([]string, 0, len(env)+len(set))
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); !replaced[name] {
			out = append(out, kv)
		}
	}
	return append(out, set...)
}

// busyRun refuses what would get in the way of a run.
func busyRun(runID int64) error {
	return wire.Errorf(api.ErrBusy, "run %d is running this step: pause the run first", runID)
}
