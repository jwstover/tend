package sessionhost

// The daemon's records (internal/api) from the domain's.

import (
	"context"
	"strconv"

	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/task"
)

type commandFunc = func(context.Context) (acpagent.Command, error)

func actor(device string) api.Actor {
	if device != "" {
		return api.Actor{Caller: api.CallerDevice, DeviceID: api.DeviceID(device)}
	}
	return api.Actor{Caller: api.CallerLocal}
}

// apiStatus is a session's status in the API's words, which have no
// unknown: a session nothing was heard from is taken to be waiting.
func apiStatus(s task.SessionStatus) api.Status {
	switch s {
	case task.SessionStarting:
		return api.StatusStarting
	case task.SessionWorking:
		return api.StatusWorking
	case task.SessionBlocked:
		return api.StatusBlocked
	case task.SessionEnded:
		return api.StatusEnded
	}
	return api.StatusIdle
}

// capabilities is what can be asked of a session now. One the daemon does
// not run has none.
func capabilities(s task.Session) []api.Capability {
	if s.Agent == "" || s.Ending {
		return []api.Capability{}
	}
	switch s.Status {
	case task.SessionIdle:
		return []api.Capability{api.CanPrompt}
	case task.SessionWorking, task.SessionBlocked:
		return []api.Capability{api.CanInterrupt}
	case task.SessionEnded:
		return []api.Capability{api.CanResume}
	}
	return []api.Capability{}
}

func sessionRecord(s task.Session) api.Session {
	out := api.Session{
		ID: api.SessionID(idText(s.ID)), TaskID: api.TaskID(idText(s.TaskID)), TaskNumber: s.TaskID,
		Host: s.Host, Agent: s.Agent, AgentSessionID: s.ExternalID, Status: apiStatus(s.Status),
		Cwd: s.Cwd, Label: s.Label, Model: s.Model, Mode: s.Mode,
		StartedAt: s.StartedAt, LastActiveAt: s.LastActiveAt, StartedBy: actor(s.StartedBy),
		Can: capabilities(s), Error: s.Error,
	}
	if out.Agent == "" {
		out.Agent = "claude" // tmux and devhub sessions are Claude's
	}
	if s.StepRunID != nil {
		out.StepRunID = api.StepRunID(strconv.FormatInt(*s.StepRunID, 10))
	}
	return out
}

func answerRecord(p task.SessionPermission) *api.ApprovalAnswer {
	if p.AnsweredAt == nil {
		return nil
	}
	return &api.ApprovalAnswer{OptionID: p.Answer, By: actor(p.DeviceID), AnsweredAt: *p.AnsweredAt}
}

func permissionRecord(ctx context.Context, s txStore, p task.SessionPermission) (api.Approval, error) {
	sess, err := s.GetSession(ctx, p.SessionID)
	if err != nil {
		return api.Approval{}, err
	}
	out := api.Approval{
		ID: api.ApprovalID(permissionPrefix + idText(p.ID)), Kind: api.ApprovalPermission,
		TaskID: api.TaskID(idText(sess.TaskID)), TaskNumber: sess.TaskID,
		SessionID: api.SessionID(idText(sess.ID)), Title: p.Title, Detail: p.Detail,
		Options: []api.ApprovalOption{}, CreatedAt: p.CreatedAt, Answer: answerRecord(p),
	}
	if sess.StepRunID != nil {
		if sr, err := s.GetStepRun(ctx, *sess.StepRunID); err == nil {
			out.RunID = api.RunID(idText(sr.RunID))
		}
	}
	for _, o := range p.Options {
		out.Options = append(out.Options, api.ApprovalOption{ID: o.ID, Label: o.Label})
	}
	return out, nil
}
