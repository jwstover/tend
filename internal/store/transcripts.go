package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/jwstover/tend/internal/store/gen"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/transcript"
)

// transcriptName is what a session's transcript file is called. Not its id,
// which SQLite hands out again once the newest session is deleted.
func transcriptName(id int64, startRequest string) string {
	if startRequest != "" {
		return startRequest
	}
	return "session-" + strconv.FormatInt(id, 10)
}

// HolderTranscript is where holder's log stands in its session's transcript.
// It reports false for a holder no session had, or whose session is gone.
func (s *Store) HolderTranscript(ctx context.Context, holder string) (task.HolderTranscript, bool, error) {
	row, err := s.q.GetHolderTranscript(ctx, holder)
	if errors.Is(err, sql.ErrNoRows) {
		return task.HolderTranscript{}, false, nil
	}
	if err != nil {
		return task.HolderTranscript{}, false, fmt.Errorf("reading the transcript of holder %s: %w", holder, err)
	}
	return task.HolderTranscript{
		Holder: row.Holder, SessionID: row.SessionID, Position: row.Position, Done: row.Done != 0, Generation: row.Generation,
		Name: transcriptName(row.SessionID, row.StartRequest), Size: row.TranscriptSize,
	}, true, nil
}

// SessionTranscript is a session's transcript as committed.
func (s *Store) SessionTranscript(ctx context.Context, sessionID int64) (task.SessionTranscript, error) {
	// The unfinished logs are read first: one that finishes in between is
	// still listed, so nothing is taken for complete with a size read before
	// its last lines were committed.
	unfinished, err := s.q.ListUnfinishedTranscripts(ctx, sessionID)
	if err != nil {
		return task.SessionTranscript{}, fmt.Errorf("reading the transcript of session %d: %w", sessionID, err)
	}
	row, err := s.q.GetSessionTranscript(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return task.SessionTranscript{}, fmt.Errorf("session %d: %w", sessionID, task.ErrSessionNotFound)
	}
	if err != nil {
		return task.SessionTranscript{}, fmt.Errorf("reading the transcript of session %d: %w", sessionID, err)
	}
	return task.SessionTranscript{
		Name: transcriptName(row.ID, row.StartRequest), Size: row.TranscriptSize,
		Holder: row.Holder, Ended: row.Status == string(task.SessionEnded), Unfinished: unfinished,
	}, nil
}

// UnfinishedTranscripts is the holders whose logs are not saved whole.
func (s *Store) UnfinishedTranscripts(ctx context.Context) ([]string, error) {
	return s.q.ListAllUnfinishedTranscripts(ctx)
}

// CommitTranscript records that the items of holder's log up to position are
// in its session's file, which is size bytes long with them. done says the
// log has been saved to its end. It reports false, changing nothing, when
// the session is gone.
func (s *Store) CommitTranscript(ctx context.Context, t task.HolderTranscript) (bool, error) {
	var ok bool
	var done int64
	if t.Done {
		done = 1
	}
	err := s.inTx(ctx, func(q *gen.Queries) error {
		n, err := q.SetTranscriptPosition(ctx, gen.SetTranscriptPositionParams{
			Position: t.Position, Done: done, Holder: t.Holder, SessionID: t.SessionID,
		})
		if err != nil || n == 0 {
			return err
		}
		ok = true
		return q.SetTranscriptSize(ctx, gen.SetTranscriptSizeParams{TranscriptSize: t.Size, ID: t.SessionID})
	})
	if err != nil {
		return false, fmt.Errorf("saving the transcript of session %d: %w", t.SessionID, err)
	}
	return ok, nil
}

// PromptDevice is the device a session's prompt came from; "" for this
// machine, or for one there is no record of.
func (s *Store) PromptDevice(ctx context.Context, sessionID, promptID int64) (string, error) {
	device, err := s.q.GetSessionPromptDevice(ctx, gen.GetSessionPromptDeviceParams{ID: promptID, SessionID: sessionID})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return device, err
}

// TranscriptNames is the files the sessions there are now may have.
func (s *Store) TranscriptNames(ctx context.Context) (map[string]bool, error) {
	rows, err := s.q.ListTranscriptSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		out[transcriptName(r.ID, r.StartRequest)] = true
	}
	return out, nil
}

// SweepTranscripts deletes the transcripts no session has: those of a task
// deleted by a tend that knows nothing of them, or cut off in the deleting.
// The files are listed before the sessions, so a new session's is safe.
func (s *Store) SweepTranscripts(ctx context.Context) error {
	files, err := transcript.Names(s.path)
	if err != nil || len(files) == 0 {
		return err
	}
	have, err := s.TranscriptNames(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, name := range files {
		if !have[name] {
			failed = errors.Join(failed, transcript.Remove(s.path, name))
		}
	}
	return failed
}
