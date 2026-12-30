package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jwstover/tend/internal/store/gen"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/transcript"
)

// ---- sessions the daemon runs over ACP ------------------------------------

func sessionsToDomain(rows []gen.AgentSession) ([]task.Session, error) {
	out := make([]task.Session, 0, len(rows))
	for _, r := range rows {
		s, err := sessionToDomain(r)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// GetSession loads a session by tend's own id, or task.ErrSessionNotFound.
func (s *Store) GetSession(ctx context.Context, id int64) (task.Session, error) {
	row, err := s.q.GetAgentSession(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return task.Session{}, fmt.Errorf("session %d: %w", id, task.ErrSessionNotFound)
	}
	if err != nil {
		return task.Session{}, fmt.Errorf("loading session %d: %w", id, err)
	}
	return sessionToDomain(row)
}

// SessionByStartRequest is the session a start request made; ok is false
// when it made none.
func (s *Store) SessionByStartRequest(ctx context.Context, key string) (task.Session, bool, error) {
	row, err := s.q.GetAgentSessionByStartRequest(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return task.Session{}, false, nil
	}
	if err != nil {
		return task.Session{}, false, fmt.Errorf("looking for a started session: %w", err)
	}
	sess, err := sessionToDomain(row)
	return sess, err == nil, err
}

// AllSessions lists every session, most recently active first.
func (s *Store) AllSessions(ctx context.Context) ([]task.Session, error) {
	rows, err := s.q.ListAllSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}
	return sessionsToDomain(rows)
}

// HeldSessions lists the sessions whose agent is kept by a holder.
func (s *Store) HeldSessions(ctx context.Context) ([]task.Session, error) {
	rows, err := s.q.ListHeldSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing held sessions: %w", err)
	}
	return sessionsToDomain(rows)
}

// CreateAgentSession records a session once its agent has given it an id,
// with the prompt it starts with, if any. startRequest is what
// SessionByStartRequest finds it by.
func (s *Store) CreateAgentSession(ctx context.Context, n task.Session, startRequest string, prompt *task.SessionPrompt) (task.Session, error) {
	var out task.Session
	err := s.inTx(ctx, func(q *gen.Queries) error {
		row, err := q.CreateAgentSession(ctx, gen.CreateAgentSessionParams{
			TaskID: n.TaskID, ExternalID: n.ExternalID, Cwd: n.Cwd, Label: n.Label, Agent: n.Agent,
			Model: n.Model, Mode: n.Mode, StartedBy: n.StartedBy, Holder: n.Holder, LogOffset: n.LogOffset,
			StartRequest: startRequest, Status: string(n.Status), WorkflowStepRunID: toNullInt64(n.StepRunID),
		})
		if err != nil {
			return fmt.Errorf("inserting a session for task %d: %w", n.TaskID, err)
		}
		if prompt != nil {
			if _, err := q.InsertSessionPrompt(ctx, gen.InsertSessionPromptParams{
				DeviceID: prompt.DeviceID, RequestID: prompt.RequestID, Body: prompt.Text,
				SessionID: row.ID, Holder: n.Holder,
			}); err != nil {
				return fmt.Errorf("saving the first prompt: %w", err)
			}
			// A session with a prompt waiting is not idle.
			if _, err := q.SetAgentSessionStatus(ctx, gen.SetAgentSessionStatusParams{
				Status: string(task.SessionWorking), ID: row.ID,
			}); err != nil {
				return err
			}
			row.Status = string(task.SessionWorking)
		}
		// In the same transaction, so that a step run never has a session
		// it does not know of: it would be started a second time.
		if n.StepRunID != nil {
			if err := q.SetStepRunSession(ctx, gen.SetStepRunSessionParams{SessionExternalID: n.ExternalID, ID: *n.StepRunID}); err != nil {
				return err
			}
			if err := q.SetStepRunLogPath(ctx, gen.SetStepRunLogPathParams{
				LogPath: transcript.Path(s.path, transcriptName(row.ID, startRequest)), ID: *n.StepRunID,
			}); err != nil {
				return err
			}
		}
		out, err = sessionToDomain(row)
		return err
	})
	return out, err
}

// StepRunSessions lists the sessions that ran a step run, oldest first.
func (s *Store) StepRunSessions(ctx context.Context, stepRunID int64) ([]task.Session, error) {
	rows, err := s.q.ListStepRunSessions(ctx, toNullInt64(&stepRunID))
	if err != nil {
		return nil, fmt.Errorf("listing the sessions of step run %d: %w", stepRunID, err)
	}
	return sessionsToDomain(rows)
}

// StepRunTranscripts is where the conversations of a step run are saved,
// oldest first.
func (s *Store) StepRunTranscripts(ctx context.Context, stepRunID int64) ([]task.StepTranscript, error) {
	rows, err := s.q.ListStepRunSessions(ctx, toNullInt64(&stepRunID))
	if err != nil {
		return nil, fmt.Errorf("listing the sessions of step run %d: %w", stepRunID, err)
	}
	var out []task.StepTranscript
	for _, r := range rows {
		if r.Agent != "" {
			out = append(out, task.StepTranscript{
				Path:       transcript.Path(s.path, transcriptName(r.ID, r.StartRequest)),
				ExternalID: r.ExternalID, Adopted: r.StartRequest == "",
			})
		}
	}
	return out, nil
}

// SessionPrompts lists a session's prompts, oldest first.
func (s *Store) SessionPrompts(ctx context.Context, sessionID int64) ([]task.SessionPrompt, error) {
	rows, err := s.q.ListSessionPrompts(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("listing the prompts of session %d: %w", sessionID, err)
	}
	out := make([]task.SessionPrompt, 0, len(rows))
	for _, r := range rows {
		out = append(out, promptToDomain(r))
	}
	return out, nil
}

// CutPrompt marks an answered prompt as cancelled after all: what its agent
// went on with by itself was stopped.
func (s *Store) CutPrompt(ctx context.Context, id int64) error {
	b, err := json.Marshal(task.TurnResult{StopReason: "cancelled"})
	if err == nil {
		err = s.q.SetSessionPromptResult(ctx, gen.SetSessionPromptResultParams{Result: string(b), ID: id})
	}
	if err != nil {
		return fmt.Errorf("cutting prompt %d short: %w", id, err)
	}
	return nil
}

// AdoptStepSession makes a step session `claude -p` ran one the daemon runs
// over ACP. It reports false when it is not such a session.
func (s *Store) AdoptStepSession(ctx context.Context, id int64) (bool, error) {
	n, err := s.q.AdoptStepSession(ctx, id)
	if err != nil {
		return false, fmt.Errorf("taking over session %d: %w", id, err)
	}
	return n > 0, nil
}

// SetStepSessionOptions sets the model and mode a step's session is next
// resumed with, "" leaving the agent's own. It does nothing to a session
// whose agent is running.
func (s *Store) SetStepSessionOptions(ctx context.Context, id int64, model, mode string) error {
	if err := s.q.SetStepSessionOptions(ctx, gen.SetStepSessionOptionsParams{Model: model, Mode: mode, ID: id}); err != nil {
		return fmt.Errorf("setting the options of session %d: %w", id, err)
	}
	return nil
}

// HoldSession records the holder about to be started for a session that has
// none. It reports false when the session has one.
func (s *Store) HoldSession(ctx context.Context, id int64, holder string, status task.SessionStatus) (bool, error) {
	n, err := s.q.SetSessionHolder(ctx, gen.SetSessionHolderParams{Holder: holder, Status: string(status), ID: id})
	if err != nil {
		return false, fmt.Errorf("saving the holder of session %d: %w", id, err)
	}
	return n > 0, nil
}

// ReleaseSession records that a session's holder is over: its open
// permission requests are cancelled and its unfinished prompts closed.
// errText says why, when nobody asked for it. It reports false when holder
// is not the session's.
func (s *Store) ReleaseSession(ctx context.Context, id int64, holder string, status task.SessionStatus, errText string) (bool, error) {
	var done bool
	err := s.inTx(ctx, func(q *gen.Queries) error {
		n, err := q.ReleaseSession(ctx, gen.ReleaseSessionParams{
			Status: string(status), Error: errText, ID: id, Holder: holder,
		})
		if err != nil || n == 0 {
			return err
		}
		done = true
		if err := q.CancelSessionPermissions(ctx, id); err != nil {
			return err
		}
		return q.FailSessionPrompts(ctx, id)
	})
	if err != nil {
		return false, fmt.Errorf("releasing session %d: %w", id, err)
	}
	return done, nil
}

// CloseIdleSession releases a session nothing is waiting on, leaving it
// idle. It reports false when something arrived for it.
func (s *Store) CloseIdleSession(ctx context.Context, id int64, holder string) (bool, error) {
	var done bool
	err := s.inTx(ctx, func(q *gen.Queries) error {
		n, err := q.CloseIdleSession(ctx, gen.CloseIdleSessionParams{ID: id, Holder: holder})
		if err != nil || n == 0 {
			return err
		}
		done = true
		return q.CancelSessionPermissions(ctx, id)
	})
	if err != nil {
		return false, fmt.Errorf("closing idle session %d: %w", id, err)
	}
	return done, nil
}

// ApplySessionUpdate saves what a record of holder's log said, with the
// offset after it. It refuses, with task.ErrSessionChanged, for a holder
// that is no longer the session's.
func (s *Store) ApplySessionUpdate(ctx context.Context, id int64, holder string, u task.SessionUpdate) error {
	err := s.inTx(ctx, func(q *gen.Queries) error {
		// The first write takes the database's lock and checks the holder.
		n, err := q.SetSessionLogOffset(ctx, gen.SetSessionLogOffsetParams{LogOffset: u.Offset, ID: id, Holder: holder})
		if err != nil {
			return err
		}
		if n == 0 {
			return task.ErrSessionChanged
		}
		row, err := q.GetAgentSession(ctx, id)
		if err != nil {
			return err
		}
		if u.Error != nil {
			if err := q.SetAgentSessionError(ctx, gen.SetAgentSessionErrorParams{Error: *u.Error, ID: id}); err != nil {
				return err
			}
		}
		if u.ExternalID != "" {
			if err := q.SetAgentSessionExternalID(ctx, gen.SetAgentSessionExternalIDParams{ExternalID: u.ExternalID, ID: id}); err != nil {
				return err
			}
		}
		if u.Model != "" || u.Mode != "" {
			model, mode := row.Model, row.Mode
			if u.Model != "" {
				model = u.Model
			}
			if u.Mode != "" {
				mode = u.Mode
			}
			if _, err := q.SetAgentSessionOptions(ctx, gen.SetAgentSessionOptionsParams{Model: model, Mode: mode, ID: id}); err != nil {
				return err
			}
		}
		if u.Prompt != 0 && u.Result != nil {
			b, err := json.Marshal(u.Result)
			if err != nil {
				return err
			}
			if err := q.SetSessionPromptResult(ctx, gen.SetSessionPromptResultParams{Result: string(b), ID: u.Prompt}); err != nil {
				return err
			}
		}
		if u.Prompt != 0 {
			if _, err := q.SetSessionPromptState(ctx, gen.SetSessionPromptStateParams{State: string(u.PromptState), ID: u.Prompt}); err != nil {
				return err
			}
		}
		if u.PromptState == task.PromptTaken {
			if err := q.MarkSessionPrompted(ctx, id); err != nil {
				return err
			}
		}
		if u.Turn {
			if err := q.MarkSessionTurn(ctx, id); err != nil {
				return err
			}
		}
		if p := u.Permission; p != nil {
			options, err := json.Marshal(p.Options)
			if err != nil {
				return err
			}
			if _, err := q.InsertSessionPermission(ctx, gen.InsertSessionPermissionParams{
				SessionID: id, Holder: holder, RpcID: p.RPCID, Title: p.Title, Detail: p.Detail, Options: string(options),
			}); err != nil {
				return err
			}
		}
		if u.Withdrawn != "" {
			p, err := q.GetSessionPermissionByRPC(ctx, gen.GetSessionPermissionByRPCParams{Holder: holder, RpcID: u.Withdrawn})
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				if _, err := q.AnswerSessionPermission(ctx, gen.AnswerSessionPermissionParams{OptionID: task.PermissionCancelled, ID: p.ID}); err != nil {
					return err
				}
			}
		}
		if u.CancelPermissions {
			if err := q.CancelSessionPermissions(ctx, id); err != nil {
				return err
			}
		}
		if r := u.Recap; r != nil {
			if r.Note != "" {
				if _, err := q.CreateLogEntry(ctx, gen.CreateLogEntryParams{
					TaskID: toNullInt64(&row.TaskID), Body: r.Note,
				}); err != nil {
					return err
				}
			}
			if r.Label != "" {
				if err := q.SetSessionLabelByID(ctx, gen.SetSessionLabelByIDParams{Label: r.Label, ID: id}); err != nil {
					return err
				}
			}
			if err := q.ClearSessionUnrecapped(ctx, id); err != nil {
				return err
			}
		}
		// Last, so that the status is the session's newest activity.
		if status := u.Status; status != "" {
			// A prompt the agent has not been sent yet is work to do.
			if status == task.SessionIdle {
				if _, err := q.GetOpenSessionPrompt(ctx, id); err == nil {
					status = task.SessionWorking
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if _, err := q.SetAgentSessionStatus(ctx, gen.SetAgentSessionStatusParams{Status: string(status), ID: id}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("updating session %d: %w", id, err)
	}
	return nil
}

// QueuePrompt accepts a prompt for the session whose holder is holder. It
// is refused with task.ErrPromptBusy while another is unfinished, and with
// task.ErrSessionChanged when the holder is no longer the session's.
func (s *Store) QueuePrompt(ctx context.Context, p task.SessionPrompt, holder string) error {
	err := s.inTx(ctx, func(q *gen.Queries) error {
		n, err := q.InsertSessionPrompt(ctx, gen.InsertSessionPromptParams{
			DeviceID: p.DeviceID, RequestID: p.RequestID, Body: p.Text, SessionID: p.SessionID, Holder: holder,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			if _, err := q.GetOpenSessionPrompt(ctx, p.SessionID); err == nil {
				return task.ErrPromptBusy
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return task.ErrSessionChanged
		}
		_, err = q.SetAgentSessionStatus(ctx, gen.SetAgentSessionStatusParams{
			Status: string(task.SessionWorking), ID: p.SessionID,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("saving a prompt for session %d: %w", p.SessionID, err)
	}
	return nil
}

// PromptByRequest is the prompt a request queued; ok is false when it
// queued none.
func (s *Store) PromptByRequest(ctx context.Context, deviceID, requestID string) (task.SessionPrompt, bool, error) {
	row, err := s.q.GetSessionPromptByRequest(ctx, gen.GetSessionPromptByRequestParams{DeviceID: deviceID, RequestID: requestID})
	if errors.Is(err, sql.ErrNoRows) {
		return task.SessionPrompt{}, false, nil
	}
	if err != nil {
		return task.SessionPrompt{}, false, fmt.Errorf("looking for a prompt: %w", err)
	}
	return promptToDomain(row), true, nil
}

// OpenPrompt is the session's unfinished prompt; ok is false with none.
func (s *Store) OpenPrompt(ctx context.Context, sessionID int64) (task.SessionPrompt, bool, error) {
	row, err := s.q.GetOpenSessionPrompt(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return task.SessionPrompt{}, false, nil
	}
	if err != nil {
		return task.SessionPrompt{}, false, fmt.Errorf("looking for a prompt of session %d: %w", sessionID, err)
	}
	return promptToDomain(row), true, nil
}

// InterruptSession drops a session's queued prompt and asks for the one the
// agent has to be interrupted.
func (s *Store) InterruptSession(ctx context.Context, id int64) error {
	err := s.inTx(ctx, func(q *gen.Queries) error {
		if err := q.CancelSessionPrompts(ctx, id); err != nil {
			return err
		}
		return q.IdleUnpromptedSession(ctx, id)
	})
	if err != nil {
		return fmt.Errorf("interrupting session %d: %w", id, err)
	}
	return nil
}

// EndSession asks for a session to stop: one with a holder is marked for
// its driver to wind down, one without is ended.
func (s *Store) EndSession(ctx context.Context, id int64) error {
	return s.inTx(ctx, func(q *gen.Queries) error {
		if _, err := q.EndSession(ctx, id); err != nil {
			return fmt.Errorf("stopping session %d: %w", id, err)
		}
		return q.CancelSessionPrompts(ctx, id)
	})
}

// GetPermission loads a permission request.
func (s *Store) GetPermission(ctx context.Context, id int64) (task.SessionPermission, error) {
	row, err := s.q.GetSessionPermission(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return task.SessionPermission{}, fmt.Errorf("permission %d: %w", id, task.ErrPermissionNotFound)
	}
	if err != nil {
		return task.SessionPermission{}, fmt.Errorf("loading permission %d: %w", id, err)
	}
	return permissionToDomain(row)
}

// PermissionByRPC finds the request a holder's agent made under an id.
func (s *Store) PermissionByRPC(ctx context.Context, holder, rpcID string) (task.SessionPermission, bool, error) {
	row, err := s.q.GetSessionPermissionByRPC(ctx, gen.GetSessionPermissionByRPCParams{Holder: holder, RpcID: rpcID})
	if errors.Is(err, sql.ErrNoRows) {
		return task.SessionPermission{}, false, nil
	}
	if err != nil {
		return task.SessionPermission{}, false, fmt.Errorf("loading a permission request: %w", err)
	}
	p, err := permissionToDomain(row)
	return p, err == nil, err
}

// OpenPermissions lists the unanswered requests of a session, or of every
// session when sessionID is 0.
func (s *Store) OpenPermissions(ctx context.Context, sessionID int64) ([]task.SessionPermission, error) {
	rows, err := s.q.ListOpenSessionPermissions(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("listing permission requests: %w", err)
	}
	out := make([]task.SessionPermission, 0, len(rows))
	for _, r := range rows {
		p, err := permissionToDomain(r)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// AnswerPermission answers a request. It reports false when it was answered
// already: the first answer wins.
func (s *Store) AnswerPermission(ctx context.Context, id int64, option, deviceID string) (bool, error) {
	n, err := s.q.AnswerSessionPermission(ctx, gen.AnswerSessionPermissionParams{
		OptionID: option, DeviceID: deviceID, ID: id,
	})
	if err != nil {
		return false, fmt.Errorf("answering permission %d: %w", id, err)
	}
	return n > 0, nil
}

func promptToDomain(r gen.SessionPrompt) task.SessionPrompt {
	var result *task.TurnResult
	if r.Result != "" {
		result = &task.TurnResult{}
		if json.Unmarshal([]byte(r.Result), result) != nil {
			result = nil
		}
	}
	return task.SessionPrompt{
		Result: result,
		ID:     r.ID, SessionID: r.SessionID, DeviceID: r.DeviceID, RequestID: r.RequestID,
		Text: r.Body, State: task.PromptState(r.State), Cancel: r.Cancel != 0,
	}
}

func permissionToDomain(r gen.SessionPermission) (task.SessionPermission, error) {
	out := task.SessionPermission{
		ID: r.ID, SessionID: r.SessionID, Holder: r.Holder, RPCID: r.RpcID,
		Title: r.Title, Detail: r.Detail, Answer: r.OptionID, DeviceID: r.DeviceID,
	}
	if err := json.Unmarshal([]byte(r.Options), &out.Options); err != nil {
		return out, fmt.Errorf("permission %d options: %w", r.ID, err)
	}
	var err error
	if out.CreatedAt, err = parseTime(r.CreatedAt); err != nil {
		return out, fmt.Errorf("permission %d created_at: %w", r.ID, err)
	}
	if out.AnsweredAt, err = parseNullTime(r.AnsweredAt); err != nil {
		return out, fmt.Errorf("permission %d answered_at: %w", r.ID, err)
	}
	return out, nil
}
