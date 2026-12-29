package sessionhost

// The session.* methods, and the permission requests of approval.*.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/daemon"
	"github.com/jwstover/tend/internal/holder"
	"github.com/jwstover/tend/internal/request"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/wire"
)

// permissionPrefix sets a permission request's approval id apart from a
// gate's.
const permissionPrefix = "p"

// Options adds the host to a daemon's options, after whatever is there
// already: the two share approval.*, the snapshot and the daemon's work.
func (h *Host) Options(o daemon.Options) daemon.Options {
	actions, handlers := map[string]daemon.Action{}, map[string]daemon.Handler{}
	for name, a := range o.Actions {
		actions[name] = a
	}
	for name, f := range o.Handlers {
		handlers[name] = f
	}
	actions[api.MethodSessionStart] = daemon.Action{Do: h.start, Check: h.checkStart,
		Hint: "Look for the session in session.list."}
	actions[api.MethodSessionPrompt] = daemon.Action{Do: h.prompt, Check: h.checkPrompt}
	actions[api.MethodSessionResume] = daemon.Action{Do: h.resume, Check: again}
	actions[api.MethodSessionSetOptions] = daemon.Action{Do: h.setOptions, Check: again}
	actions[api.MethodSessionInterrupt] = h.onSession(func(ctx context.Context, s txStore, id int64) error {
		return s.InterruptSession(ctx, id)
	})
	actions[api.MethodSessionStopBackground] = daemon.Action{Do: h.stopBackground, Check: again}
	actions[api.MethodSessionStop] = h.onSession(func(ctx context.Context, s txStore, id int64) error {
		return s.EndSession(ctx, id)
	})
	actions[api.MethodApprovalAnswer] = h.answerAction(actions[api.MethodApprovalAnswer])
	handlers[api.MethodSessionList] = h.sessionList
	handlers[api.MethodSessionGet] = h.sessionGet
	handlers[api.MethodSessionTranscript] = h.sessionTranscript
	handlers[api.MethodApprovalList] = h.approvalList(handlers[api.MethodApprovalList])
	o.Actions, o.Handlers = actions, handlers
	o.Snapshot = h.snapshot(o.Snapshot)
	o.Work = h.work(o.Work)
	return o
}

// again is the Check of a change that can safely be made twice.
func again(context.Context, daemon.Request) (daemon.Outcome, any, error) {
	return daemon.DidNotHappen, nil, nil
}

func decode[P any](raw json.RawMessage) (P, error) {
	var p P
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, &wire.Error{Code: wire.CodeInvalidParams, Message: "bad parameters: " + err.Error()}
	}
	return p, nil
}

// number reads an id the daemon once handed out.
func number[T ~string](what string, v T) (int64, error) {
	n, err := strconv.ParseInt(string(v), 10, 64)
	if err != nil || n <= 0 {
		return 0, wire.Errorf(api.ErrNotFound, "no %s %q", what, string(v))
	}
	return n, nil
}

func idText(id int64) string { return strconv.FormatInt(id, 10) }

// ours loads a session the daemon runs.
func ours(ctx context.Context, s txStore, sessionID api.SessionID) (task.Session, error) {
	id, err := number("session", sessionID)
	if err != nil {
		return task.Session{}, err
	}
	sess, err := s.GetSession(ctx, id)
	if errors.Is(err, task.ErrSessionNotFound) {
		return sess, wire.Errorf(api.ErrNotFound, "%v", err)
	}
	if err != nil {
		return sess, err
	}
	if sess.Agent == "" {
		where := "in tmux"
		if sess.Host != "" {
			where = "in " + sess.Host
		}
		return sess, wire.Errorf(api.ErrUnsupported, "session %d runs %s, not in the tend daemon", id, where)
	}
	return sess, nil
}

func result(ctx context.Context, s txStore, id int64) (any, error) {
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	return api.SessionResult{Session: sessionRecord(sess)}, nil
}

// onSession is a change to the database alone.
func (h *Host) onSession(do func(ctx context.Context, s txStore, id int64) error) daemon.Action {
	return daemon.Action{Write: func(ctx context.Context, tx request.Tx, req daemon.Request) (any, error) {
		s, ok := tx.(txStore)
		if !ok {
			return nil, errors.New("the database cannot change sessions")
		}
		p, err := decode[api.SessionActionParams](req.Params)
		if err != nil {
			return nil, err
		}
		sess, err := ours(ctx, s, p.SessionID)
		if err != nil {
			return nil, err
		}
		if err := free(ctx, s, sess); err != nil {
			return nil, err
		}
		if err := do(ctx, s, sess.ID); err != nil {
			return nil, err
		}
		return result(ctx, s, sess.ID)
	}}
}

// ---- start, prompt, resume, set_options -----------------------------------

func (h *Host) start(ctx context.Context, req daemon.Request) (any, error) {
	p, err := decode[api.SessionStartParams](req.Params)
	if err != nil {
		return nil, err
	}
	key := requestKey("s-", string(req.DeviceID), string(req.ID))
	if sess, ok, err := h.store.SessionByStartRequest(ctx, key); err != nil {
		return nil, err
	} else if ok {
		return api.SessionResult{Session: sessionRecord(sess)}, nil
	}
	a, ok := h.agents[p.Agent]
	if !ok {
		return nil, wire.Errorf(api.ErrInvalid, "unknown agent %q: tend runs %s", p.Agent, strings.Join(h.names(), " and "))
	}
	taskID, err := number("task", p.TaskID)
	if err != nil {
		return nil, err
	}
	t, err := h.store.GetTask(ctx, taskID)
	if errors.Is(err, task.ErrTaskNotFound) {
		return nil, wire.Errorf(api.ErrNotFound, "no task %d", taskID)
	}
	if err != nil {
		return nil, err
	}
	cwd := p.Cwd
	if cwd == "" {
		if cwd, err = h.defaultCwd(ctx, t); err != nil {
			return nil, err
		}
	}
	if err := checkDir(cwd); err != nil {
		return nil, err
	}
	hd, err := h.startHolder(ctx, a.Command, key, cwd)
	if err != nil {
		return nil, err
	}
	var prompt *task.SessionPrompt
	if strings.TrimSpace(p.Prompt) != "" {
		prompt = &task.SessionPrompt{DeviceID: string(req.DeviceID), RequestID: string(req.ID), Text: p.Prompt}
	}
	d := h.drive(hd, setup{
		agent: a, taskID: taskID, cwd: cwd, model: p.Model, mode: p.Mode,
		create: func(ctx context.Context, externalID, model, mode string, offset int64) (task.Session, error) {
			return h.store.CreateAgentSession(ctx, task.Session{
				TaskID: taskID, ExternalID: externalID, Cwd: cwd, Label: t.Title, Agent: a.Name(),
				Model: model, Mode: mode, StartedBy: string(req.DeviceID), Holder: key, LogOffset: offset,
				Status: task.SessionIdle,
			}, key, prompt)
		},
	})
	if err := wait(ctx, d); err != nil {
		return nil, err
	}
	d.poke()
	sess, ok, err := h.store.SessionByStartRequest(ctx, key)
	if err != nil || !ok {
		return nil, errors.Join(err, errors.New("the started session is not there"))
	}
	return api.SessionResult{Session: sessionRecord(sess)}, nil
}

func (h *Host) checkStart(ctx context.Context, req daemon.Request) (daemon.Outcome, any, error) {
	sess, ok, err := h.store.SessionByStartRequest(ctx, requestKey("s-", string(req.DeviceID), string(req.ID)))
	switch {
	case err != nil:
		return daemon.CannotTell, nil, err
	case ok:
		return daemon.Happened, api.SessionResult{Session: sessionRecord(sess)}, nil
	}
	// With no session there is no prompt, and start takes up the holder
	// it may have left.
	return daemon.DidNotHappen, nil, nil
}

func (h *Host) names() []string {
	var names []string
	for name := range h.agents {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (h *Host) defaultCwd(ctx context.Context, t task.Task) (string, error) {
	sessions, err := h.store.ListSessionsForTask(ctx, t.ID)
	if err != nil {
		return "", err
	}
	projects, err := h.store.ListProjects(ctx)
	if err != nil {
		return "", err
	}
	var project task.Project
	for _, p := range projects {
		if p.ID == t.ProjectID {
			project = p
		}
	}
	cwd := task.DefaultCwd(sessions, project)
	if cwd == "" {
		return "", wire.Errorf(api.ErrInvalid, "neither task %d nor its project says where to work: give a cwd", t.ID)
	}
	return cwd, nil
}

func checkDir(cwd string) error {
	if !filepath.IsAbs(cwd) {
		return wire.Errorf(api.ErrInvalid, "cwd %q is not an absolute path", cwd)
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return wire.Errorf(api.ErrInvalid, "cwd %q is not a directory", cwd)
	}
	return nil
}

// startHolder starts an agent under key, with env added to its own.
func (h *Host) startHolder(ctx context.Context, command commandFunc, key, cwd string, env ...string) (*holder.Holder, error) {
	cmd, err := command(ctx)
	if err != nil {
		return nil, unavailable("%v", err)
	}
	cmd.Env = withEnv(cmd.Env, env)
	hd, err := h.holders.Start(ctx, holder.Request{RequestID: key, Argv: cmd.Argv, Cwd: cwd, Env: cmd.Env})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, unavailable("starting the agent: %v", err)
	}
	return hd, nil
}

// ensure has the session's agent running and ready, starting a holder named
// key if it has none. The caller holds the session's lock.
func (h *Host) ensure(ctx context.Context, sessionID int64, key string) (*driver, error) {
	sess, err := h.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	a, ok := h.agents[sess.Agent]
	if !ok {
		return nil, wire.Errorf(api.ErrUnsupported, "this tend cannot run the agent %q", sess.Agent)
	}
	s := setup{sessionID: sess.ID, agent: a, taskID: sess.TaskID, cwd: sess.Cwd}
	if sess.Holder != "" {
		if d := h.driverOf(sess.Holder); d != nil {
			return d, wait(ctx, d)
		}
		hd, outcome := h.holders.Lookup("", sess.Holder)
		switch {
		case outcome == holder.Created:
			d := h.drive(hd, s)
			return d, wait(ctx, d)
		case outcome != holder.NotCreated:
			return nil, unavailable("cannot tell whether the session's agent is running; try again")
		case sess.Holder != key: // one that never started
			if _, err := h.store.ReleaseSession(ctx, sess.ID, sess.Holder, sess.Status, ""); err != nil {
				return nil, err
			}
			h.neverStarted(ctx, sess.ID, sess.Holder)
			sess.Holder = ""
		}
	}
	if err := h.finishEarlier(ctx, sess.ID, key); err != nil {
		return nil, err
	}
	if err := checkDir(sess.Cwd); err != nil {
		return nil, err
	}
	if _, err := a.Command(ctx); err != nil {
		return nil, unavailable("%v", err) // before anything is changed
	}
	if sess.Holder == "" {
		ok, err := h.store.HoldSession(ctx, sess.ID, key, task.SessionStarting)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, wire.Errorf(api.ErrBusy, "session %d is being started already", sess.ID)
		}
	}
	var env []string
	if sess.StepRunID != nil {
		env = h.stepEnv(*sess.StepRunID)
	}
	hd, err := h.startHolder(ctx, a.Command, key, sess.Cwd, env...)
	if err != nil {
		if ctx.Err() == nil {
			_, _ = h.store.ReleaseSession(ctx, sess.ID, key, sess.Status, err.Error())
			h.neverStarted(ctx, sess.ID, key)
		}
		return nil, err
	}
	d := h.drive(hd, s)
	return d, wait(ctx, d)
}

func (h *Host) prompt(ctx context.Context, req daemon.Request) (any, error) {
	p, err := decode[api.SessionPromptParams](req.Params)
	if err != nil {
		return nil, err
	}
	sess, err := ours(ctx, h.store, p.SessionID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.Text) == "" {
		return nil, wire.Errorf(api.ErrInvalid, "a prompt needs some text")
	}
	if err := free(ctx, h.store, sess); err != nil {
		return nil, err
	}
	defer h.lock(sess.ID)()
	if _, ok, err := h.store.PromptByRequest(ctx, string(req.DeviceID), string(req.ID)); err != nil {
		return nil, err
	} else if ok {
		return result(ctx, h.store, sess.ID)
	}
	busy := wire.Errorf(api.ErrBusy, "session %d: %v", sess.ID, task.ErrPromptBusy)
	// A session can be closed for being idle between being found ready
	// and taking the prompt, and is then resumed.
	for range 3 {
		if sess, err = h.store.GetSession(ctx, sess.ID); err != nil {
			return nil, err
		}
		if sess.Ending || sess.Status == task.SessionEnded && sess.Holder == "" {
			return nil, wire.Errorf(api.ErrEnded, "session %d has ended: resume it first", sess.ID)
		}
		if _, open, err := h.store.OpenPrompt(ctx, sess.ID); err != nil {
			return nil, err
		} else if open {
			return nil, busy
		}
		d, err := h.ensure(ctx, sess.ID, requestKey("p-", string(req.DeviceID), string(req.ID)))
		if err != nil {
			return nil, err
		}
		err = h.store.QueuePrompt(ctx, task.SessionPrompt{
			SessionID: sess.ID, DeviceID: string(req.DeviceID), RequestID: string(req.ID), Text: p.Text,
		}, d.name())
		switch {
		case errors.Is(err, task.ErrSessionChanged):
			<-d.gone
			continue
		case errors.Is(err, task.ErrPromptBusy):
			return nil, busy
		case err != nil:
			return nil, err
		}
		d.poke()
		return result(ctx, h.store, sess.ID)
	}
	return nil, wire.Errorf(api.ErrBusy, "session %d keeps being closed; try again", sess.ID)
}

func (h *Host) checkPrompt(ctx context.Context, req daemon.Request) (daemon.Outcome, any, error) {
	prompt, ok, err := h.store.PromptByRequest(ctx, string(req.DeviceID), string(req.ID))
	switch {
	case err != nil:
		return daemon.CannotTell, nil, err
	case !ok:
		return daemon.DidNotHappen, nil, nil
	}
	v, err := result(ctx, h.store, prompt.SessionID)
	return daemon.Happened, v, err
}

func (h *Host) resume(ctx context.Context, req daemon.Request) (any, error) {
	p, err := decode[api.SessionActionParams](req.Params)
	if err != nil {
		return nil, err
	}
	// Taking over a step `claude -p` ran starts with resuming its session.
	if id, err := number("session", p.SessionID); err == nil {
		if sess, err := h.store.GetSession(ctx, id); err == nil && sess.Agent == "" {
			if err := free(ctx, h.store, sess); err != nil {
				return nil, err
			}
			if _, err := h.store.AdoptStepSession(ctx, id); err != nil {
				return nil, err
			}
		}
	}
	sess, err := ours(ctx, h.store, p.SessionID)
	if err != nil {
		return nil, err
	}
	if err := free(ctx, h.store, sess); err != nil {
		return nil, err
	}
	defer h.lock(sess.ID)()
	if sess, err = h.store.GetSession(ctx, sess.ID); err != nil {
		return nil, err
	}
	if sess.Ending {
		return nil, wire.Errorf(api.ErrBusy, "session %d is stopping; resume it once it has ended", sess.ID)
	}
	if a, ok := h.agents[sess.Agent]; ok && !a.CanResume() {
		return nil, wire.Errorf(api.ErrUnsupported, "%s cannot resume a session", a.Title())
	}
	if _, err := h.ensure(ctx, sess.ID, requestKey("u-", string(req.DeviceID), string(req.ID))); err != nil {
		return nil, err
	}
	return result(ctx, h.store, sess.ID)
}

func (h *Host) setOptions(ctx context.Context, req daemon.Request) (any, error) {
	p, err := decode[api.SessionSetOptionsParams](req.Params)
	if err != nil {
		return nil, err
	}
	sess, err := ours(ctx, h.store, p.SessionID)
	if err != nil {
		return nil, err
	}
	if p.Model == "" && p.Mode == "" {
		return nil, wire.Errorf(api.ErrInvalid, "nothing to change: give a model or a mode")
	}
	if err := free(ctx, h.store, sess); err != nil {
		return nil, err
	}
	defer h.lock(sess.ID)()
	if sess, err = h.store.GetSession(ctx, sess.ID); err != nil {
		return nil, err
	}
	if sess.Ending || sess.Status == task.SessionEnded && sess.Holder == "" {
		return nil, wire.Errorf(api.ErrEnded, "session %d has ended: resume it first", sess.ID)
	}
	key := requestKey("o-", string(req.DeviceID), string(req.ID))
	d, err := h.ensure(ctx, sess.ID, key)
	if err != nil {
		return nil, err
	}
	c := &options{key: key, model: p.Model, mode: p.Mode, done: make(chan error, 1)}
	select {
	case d.changes <- c:
	case <-d.gone:
		return nil, d.failure()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case err = <-c.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return result(ctx, h.store, sess.ID)
}

// stopBackground asks the running agent to stop what it has left running.
// It does not wait: the transcript says what stopped. It takes no session
// lock, so that it cannot be held up behind a resume.
func (h *Host) stopBackground(ctx context.Context, req daemon.Request) (any, error) {
	p, err := decode[api.SessionActionParams](req.Params)
	if err != nil {
		return nil, err
	}
	sess, err := ours(ctx, h.store, p.SessionID)
	if err != nil {
		return nil, err
	}
	if err := free(ctx, h.store, sess); err != nil {
		return nil, err
	}
	// With no agent there is nothing running, and none is started to ask. A
	// daemon that has just started may not have taken up the one there is.
	unlock := h.lock(sess.ID)
	h.attachHeld(ctx, sess)
	unlock()
	if d := h.driverOf(sess.Holder); sess.Holder != "" && d != nil {
		select {
		case d.stops <- requestKey("b-", string(req.DeviceID), string(req.ID)):
		case <-d.gone:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return result(ctx, h.store, sess.ID)
}

// ---- approvals ------------------------------------------------------------

// answerAction answers a permission request, and leaves any other approval
// to next.
func (h *Host) answerAction(next daemon.Action) daemon.Action {
	return daemon.Action{Write: func(ctx context.Context, tx request.Tx, req daemon.Request) (any, error) {
		p, err := decode[api.ApprovalAnswerParams](req.Params)
		if err != nil {
			return nil, err
		}
		rest, mine := strings.CutPrefix(string(p.ApprovalID), permissionPrefix)
		if !mine {
			if next.Write == nil {
				return nil, wire.Errorf(api.ErrNotFound, "no approval %q", p.ApprovalID)
			}
			return next.Write(ctx, tx, req)
		}
		s, ok := tx.(txStore)
		if !ok {
			return nil, errors.New("the database cannot answer permissions")
		}
		id, err := number("approval", rest)
		if err != nil {
			return nil, err
		}
		load := func() (task.SessionPermission, error) {
			perm, err := s.GetPermission(ctx, id)
			if errors.Is(err, task.ErrPermissionNotFound) {
				err = wire.Errorf(api.ErrNotFound, "no approval %q", p.ApprovalID)
			}
			return perm, err
		}
		perm, err := load()
		if err != nil {
			return nil, err
		}
		if perm.AnsweredAt != nil {
			return nil, alreadyAnswered(perm)
		}
		if !slices.ContainsFunc(perm.Options, func(o task.PermissionOption) bool { return o.ID == p.OptionID }) {
			return nil, wire.Errorf(api.ErrInvalid, "%q is not an option of approval %s", p.OptionID, p.ApprovalID)
		}
		won, err := s.AnswerPermission(ctx, id, p.OptionID, string(req.DeviceID))
		if err != nil {
			return nil, err
		}
		if perm, err = load(); err != nil {
			return nil, err
		}
		if !won {
			return nil, alreadyAnswered(perm)
		}
		rec, err := permissionRecord(ctx, s, perm)
		return api.ApprovalAnswerResult{Approval: rec}, err
	}}
}

func alreadyAnswered(p task.SessionPermission) error {
	e := wire.Errorf(api.ErrAlreadyAnswered, "%s: already answered: %s", p.Title, p.Answer)
	e.Data.Answer = answerRecord(p)
	return e
}

// approvalList adds the permission requests to what next lists.
func (h *Host) approvalList(next daemon.Handler) daemon.Handler {
	return func(ctx context.Context, call *daemon.Call) (any, error) {
		p, err := decode[api.ApprovalListParams](call.Params)
		if err != nil {
			return nil, err
		}
		out := api.ApprovalListResult{Approvals: []api.Approval{}}
		if p.SessionID == "" && next != nil {
			v, err := next(ctx, call)
			if err != nil {
				return nil, err
			}
			if l, ok := v.(api.ApprovalListResult); ok {
				out = l
			}
		}
		var sessionID int64
		if p.SessionID != "" {
			if sessionID, err = number("session", p.SessionID); err != nil {
				return nil, err
			}
		}
		perms, err := h.permissions(ctx, sessionID)
		for _, a := range perms {
			if p.RunID == "" || a.RunID == p.RunID {
				out.Approvals = append(out.Approvals, a)
			}
		}
		return out, err
	}
}

func (h *Host) permissions(ctx context.Context, sessionID int64) ([]api.Approval, error) {
	open, err := h.store.OpenPermissions(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := []api.Approval{}
	for _, p := range open {
		rec, err := permissionRecord(ctx, h.store, p)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// ---- reads ----------------------------------------------------------------

func (h *Host) sessionList(ctx context.Context, call *daemon.Call) (any, error) {
	p, err := decode[api.SessionListParams](call.Params)
	if err != nil {
		return nil, err
	}
	var sessions []task.Session
	if p.TaskID != "" {
		taskID, err := number("task", p.TaskID)
		if err != nil {
			return nil, err
		}
		sessions, err = h.store.ListSessionsForTask(ctx, taskID)
		if err != nil {
			return nil, err
		}
	} else if sessions, err = h.store.AllSessions(ctx); err != nil {
		return nil, err
	}
	out := api.SessionListResult{Sessions: []api.Session{}}
	for _, s := range sessions {
		if p.LiveOnly && s.Status == task.SessionEnded {
			continue
		}
		out.Sessions = append(out.Sessions, sessionRecord(s))
	}
	return out, nil
}

func (h *Host) sessionGet(ctx context.Context, call *daemon.Call) (any, error) {
	p, err := decode[api.SessionGetParams](call.Params)
	if err != nil {
		return nil, err
	}
	id, err := number("session", p.SessionID)
	if err != nil {
		return nil, err
	}
	sess, err := h.store.GetSession(ctx, id)
	if errors.Is(err, task.ErrSessionNotFound) {
		return nil, wire.Errorf(api.ErrNotFound, "%v", err)
	}
	if err != nil {
		return nil, err
	}
	return api.SessionResult{Session: sessionRecord(sess)}, nil
}
