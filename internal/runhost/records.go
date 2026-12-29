package runhost

// The daemon's records (internal/api) from the domain's.

import (
	"context"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/workflow"
)

// recordStore is what building records reads.
type recordStore interface {
	GetWorkflow(ctx context.Context, id int64) (workflow.Workflow, error)
	GetStep(ctx context.Context, id int64) (workflow.Step, error)
	GetStepRun(ctx context.Context, id int64) (workflow.StepRun, error)
	OutgoingEdges(ctx context.Context, stepID int64) ([]workflow.Edge, error)
	RunScheduleID(ctx context.Context, runID int64) (int64, error)
}

func runRecord(ctx context.Context, s recordStore, run workflow.Run, driving bool) (api.Run, error) {
	out := api.Run{
		ID: api.RunID(idText(run.ID)), WorkflowID: api.WorkflowID(idText(run.WorkflowID)),
		TaskID: api.TaskID(idText(run.TaskID)), TaskNumber: run.TaskID, Cwd: run.Cwd,
		State: api.RunState(run.State), Error: run.Error, Driving: driving,
		StartedAt: run.StartedAt, EndedAt: run.EndedAt,
	}
	wf, err := s.GetWorkflow(ctx, run.WorkflowID)
	if err != nil {
		return out, err
	}
	out.WorkflowName = wf.Name
	sid, err := s.RunScheduleID(ctx, run.ID)
	if err != nil {
		return out, err
	}
	if sid != 0 {
		out.ScheduleID = api.ScheduleID(idText(sid))
	}
	if run.CurrentStepRunID != nil {
		sr, err := s.GetStepRun(ctx, *run.CurrentStepRunID)
		if err != nil {
			return out, err
		}
		step, err := stepRecord(ctx, s, sr)
		if err != nil {
			return out, err
		}
		out.CurrentStepRunID, out.CurrentStepName, out.CurrentStep = step.ID, step.StepName, &step
	}
	return out, nil
}

func stepRecord(ctx context.Context, s recordStore, sr workflow.StepRun) (api.StepRun, error) {
	st, err := s.GetStep(ctx, sr.StepID)
	if err != nil {
		return api.StepRun{}, err
	}
	return api.StepRun{
		ID: api.StepRunID(idText(sr.ID)), RunID: api.RunID(idText(sr.RunID)), StepID: api.StepID(idText(sr.StepID)),
		StepName: st.Name, StepKind: api.StepKind(st.Kind), Iteration: sr.Iteration, Agent: sr.Agent,
		AgentSessionID: sr.SessionExternalID, PromptRendered: sr.PromptRendered, SystemPrompt: sr.SystemPrompt,
		Model: sr.Model, PermissionMode: sr.PermissionMode, AdvisorModel: sr.AdvisorModel,
		Input: sr.Input, Feedback: sr.Feedback, Outcome: sr.Outcome, Deliverable: sr.Deliverable,
		LogPath: sr.LogPath, StartedAt: sr.StartedAt, EndedAt: sr.EndedAt,
	}, nil
}

func answerRecord(a workflow.Approval) *api.ApprovalAnswer {
	if a.AnsweredAt == nil {
		return nil
	}
	by := api.Actor{Caller: api.CallerLocal}
	if a.DeviceID != "" {
		by = api.Actor{Caller: api.CallerDevice, DeviceID: api.DeviceID(a.DeviceID)}
	}
	return &api.ApprovalAnswer{OptionID: a.Outcome, Message: a.Message, By: by, AnsweredAt: *a.AnsweredAt}
}

func approvalRecord(ctx context.Context, s recordStore, a workflow.Approval) (api.Approval, error) {
	sr, err := s.GetStepRun(ctx, a.StepRunID)
	if err != nil {
		return api.Approval{}, err
	}
	edges, err := s.OutgoingEdges(ctx, sr.StepID)
	if err != nil {
		return api.Approval{}, err
	}
	return api.Approval{
		ID: api.ApprovalID(idText(a.ID)), Kind: api.ApprovalGate,
		TaskID: api.TaskID(idText(a.TaskID)), TaskNumber: a.TaskID, RunID: api.RunID(idText(a.RunID)),
		Title: a.Title, Detail: a.Detail, Options: gateOptions(edges),
		CreatedAt: a.CreatedAt, Answer: answerRecord(a),
	}, nil
}
