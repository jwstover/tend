package daemonclient

// The session methods as the TUI calls them, with tend's own ids.

import (
	"context"
	"errors"
	"strconv"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/transcript"
)

// Sessions drives the daemon's sessions over ACP and follows their
// transcripts. It connects, starting the daemon if need be, on the first
// call that needs it, so making one costs nothing. It is safe for
// concurrent use.
//
// The daemon answers one connection's calls in order, and a start or a
// resume can take minutes, so there are two: slow carries those, and quick
// carries interrupt, stop, approval answers and transcript streams, which
// must not wait behind them.
type Sessions struct {
	slow, quick *Runs // for their lazy dialling and resending
}

// NewSessions makes a Sessions for the daemon opts describe.
func NewSessions(opts Options) *Sessions {
	return &Sessions{slow: NewRuns(opts), quick: NewRuns(opts)}
}

// Close drops the connections. The daemon and its sessions keep running.
func (s *Sessions) Close() error {
	return errors.Join(s.slow.Close(), s.quick.Close())
}

func sessionID(id int64) api.SessionID { return api.SessionID(strconv.FormatInt(id, 10)) }

// Start starts an agent on a task in cwd and returns the session's id once
// the agent is ready for a prompt.
func (s *Sessions) Start(ctx context.Context, taskID int64, agent, cwd string) (int64, error) {
	var res api.SessionResult
	if err := s.slow.call(ctx, api.MethodSessionStart, api.SessionStartParams{
		RequestID: NewRequestID(), TaskID: api.TaskID(strconv.FormatInt(taskID, 10)), Agent: agent, Cwd: cwd,
	}, &res); err != nil {
		return 0, err
	}
	return strconv.ParseInt(string(res.Session.ID), 10, 64)
}

// Prompt sends a prompt, resuming a session closed while idle.
func (s *Sessions) Prompt(ctx context.Context, id int64, text string) error {
	return s.slow.call(ctx, api.MethodSessionPrompt,
		api.SessionPromptParams{RequestID: NewRequestID(), SessionID: sessionID(id), Text: text}, nil)
}

// Resume starts an ended session again.
func (s *Sessions) Resume(ctx context.Context, id int64) error {
	return s.slow.call(ctx, api.MethodSessionResume,
		api.SessionActionParams{RequestID: NewRequestID(), SessionID: sessionID(id)}, nil)
}

// SetOptions changes a session's model or mode; "" keeps the one it has.
// It resumes a session closed while idle.
func (s *Sessions) SetOptions(ctx context.Context, id int64, model, mode string) error {
	return s.slow.call(ctx, api.MethodSessionSetOptions, api.SessionSetOptionsParams{
		RequestID: NewRequestID(), SessionID: sessionID(id), Model: model, Mode: mode,
	}, nil)
}

// Interrupt stops the turn under way.
func (s *Sessions) Interrupt(ctx context.Context, id int64) error {
	return s.quick.call(ctx, api.MethodSessionInterrupt,
		api.SessionActionParams{RequestID: NewRequestID(), SessionID: sessionID(id)}, nil)
}

// Stop ends a session.
func (s *Sessions) Stop(ctx context.Context, id int64) error {
	return s.quick.call(ctx, api.MethodSessionStop,
		api.SessionActionParams{RequestID: NewRequestID(), SessionID: sessionID(id)}, nil)
}

// StopBackground stops the commands the agent left running.
func (s *Sessions) StopBackground(ctx context.Context, id int64) error {
	return s.quick.call(ctx, api.MethodSessionStopBackground,
		api.SessionActionParams{RequestID: NewRequestID(), SessionID: sessionID(id)}, nil)
}

// Answer answers the permission request with the database id permission.
// One someone else answered first is refused with already_answered, naming
// the answer.
func (s *Sessions) Answer(ctx context.Context, permission int64, option string) error {
	return s.quick.call(ctx, api.MethodApprovalAnswer, api.ApprovalAnswerParams{
		RequestID: NewRequestID(), OptionID: option,
		// The daemon's ids for permission requests; gates have bare numbers.
		ApprovalID: api.ApprovalID("p" + strconv.FormatInt(permission, 10)),
	}, nil)
}

// Follow is Client.FollowTranscript on the quick connection.
func (s *Sessions) Follow(ctx context.Context, id int64, conv *transcript.Conversation, changed func()) error {
	c, err := s.quick.dial(ctx)
	if err != nil {
		return err
	}
	return c.FollowTranscript(ctx, sessionID(id), conv, changed)
}
