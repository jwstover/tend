package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jwstover/tend/internal/store/gen"
	"github.com/jwstover/tend/internal/workflow"
)

// GetApproval loads one approval, answered or not.
func (s *Store) GetApproval(ctx context.Context, id int64) (workflow.Approval, error) {
	row, err := s.q.GetApproval(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return workflow.Approval{}, fmt.Errorf("approval %d: %w", id, workflow.ErrApprovalNotFound)
	}
	if err != nil {
		return workflow.Approval{}, fmt.Errorf("loading approval %d: %w", id, err)
	}
	return approvalToDomain(row)
}

// OpenApprovals lists the gates that can be answered now: unanswered, with
// their run waiting at them. runID 0 means every run.
func (s *Store) OpenApprovals(ctx context.Context, runID int64) ([]workflow.Approval, error) {
	rows, err := s.q.ListOpenApprovals(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("listing open approvals: %w", err)
	}
	out := make([]workflow.Approval, 0, len(rows))
	for _, r := range rows {
		a, err := approvalToDomain(r)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// SetApprovalDevice records which paired device answered.
func (s *Store) SetApprovalDevice(ctx context.Context, id int64, deviceID string) error {
	if err := s.q.SetApprovalDevice(ctx, gen.SetApprovalDeviceParams{DeviceID: deviceID, ID: id}); err != nil {
		return fmt.Errorf("recording who answered approval %d: %w", id, err)
	}
	return nil
}

// QueueRun takes a live run back to pending for the daemon to drive. A
// failed run's reason stays on the row for its runner to read. A run that
// has ended is refused with workflow.ErrRunEnded.
func (s *Store) QueueRun(ctx context.Context, id int64) error {
	n, err := s.q.QueueRun(ctx, id)
	if err != nil {
		return fmt.Errorf("queueing run %d: %w", id, err)
	}
	if n == 0 {
		if _, err := s.GetRun(ctx, id); err != nil {
			return err
		}
		return fmt.Errorf("run %d: %w", id, workflow.ErrRunEnded)
	}
	return nil
}

// RunScheduleID is the schedule that started a run, 0 for one started by
// hand.
func (s *Store) RunScheduleID(ctx context.Context, runID int64) (int64, error) {
	id, err := s.q.GetRunScheduleID(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("run %d: %w", runID, workflow.ErrRunNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("loading run %d: %w", runID, err)
	}
	return id.Int64, nil
}

func approvalToDomain(r gen.Approval) (workflow.Approval, error) {
	created, err := parseTime(r.CreatedAt)
	if err != nil {
		return workflow.Approval{}, fmt.Errorf("approval %d created_at: %w", r.ID, err)
	}
	answered, err := parseNullTime(r.AnsweredAt)
	if err != nil {
		return workflow.Approval{}, fmt.Errorf("approval %d answered_at: %w", r.ID, err)
	}
	return workflow.Approval{
		ID: r.ID, RunID: r.RunID, StepRunID: r.StepRunID, TaskID: r.TaskID,
		Title: r.Title, Detail: r.Detail, Outcome: r.OptionID, Message: r.Message,
		DeviceID: r.DeviceID, CreatedAt: created, AnsweredAt: answered,
	}, nil
}

// ListRuns returns every run, newest first.
func (s *Store) ListRuns(ctx context.Context) ([]workflow.Run, error) {
	rows, err := s.q.ListRuns(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing runs: %w", err)
	}
	return runsToDomain(rows)
}
