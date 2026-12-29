-- +goose Up
-- Workflow steps run over ACP, on any agent (tend task #335). Every step
-- there was before this ran Claude.
ALTER TABLE workflow_steps ADD COLUMN agent TEXT NOT NULL DEFAULT 'claude';
ALTER TABLE workflow_step_runs ADD COLUMN agent TEXT NOT NULL DEFAULT 'claude';
-- How a turn ended, as JSON (task.TurnResult); '' while it has not, or when
-- it was cut off with its agent.
ALTER TABLE session_prompts ADD COLUMN result TEXT NOT NULL DEFAULT '';

CREATE INDEX agent_sessions_step_run ON agent_sessions(workflow_step_run_id);

-- +goose Down
DROP INDEX agent_sessions_step_run;
ALTER TABLE session_prompts DROP COLUMN result;
ALTER TABLE workflow_step_runs DROP COLUMN agent;
ALTER TABLE workflow_steps DROP COLUMN agent;
