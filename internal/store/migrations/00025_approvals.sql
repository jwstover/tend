-- +goose Up
-- A gate waiting for a decision, as a record (tend task #329). Triggers
-- write it rather than Go, so that a gate is recorded and marked answered
-- whoever writes the step run: the daemon, the MCP server, or a runner
-- still alive in tmux from before the upgrade.
CREATE TABLE approvals (
  id          INTEGER PRIMARY KEY,
  kind        TEXT NOT NULL DEFAULT 'gate' CHECK (kind IN ('gate', 'permission')),
  run_id      INTEGER NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
  step_run_id INTEGER NOT NULL UNIQUE REFERENCES workflow_step_runs(id) ON DELETE CASCADE,
  task_id     INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  title       TEXT NOT NULL,
  detail      TEXT NOT NULL DEFAULT '',   -- the gate's input
  option_id   TEXT NOT NULL DEFAULT '',   -- the outcome chosen; '' while open
  message     TEXT NOT NULL DEFAULT '',
  device_id   TEXT NOT NULL DEFAULT '',   -- paired device that answered (tend task #341); '' = this machine
  created_at  TEXT NOT NULL DEFAULT (datetime('now')),
  answered_at TEXT
);

CREATE INDEX approvals_open ON approvals(run_id) WHERE answered_at IS NULL;

-- +goose StatementBegin
CREATE TRIGGER approvals_open_gate AFTER INSERT ON workflow_step_runs
WHEN NEW.ended_at IS NULL
  AND (SELECT kind FROM workflow_steps WHERE id = NEW.step_id) = 'gate'
BEGIN
  INSERT INTO approvals (run_id, step_run_id, task_id, title, detail)
  SELECT NEW.run_id, NEW.id, r.task_id, s.name, NEW.input
  FROM workflow_runs r, workflow_steps s
  WHERE r.id = NEW.run_id AND s.id = NEW.step_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER approvals_answer_gate AFTER UPDATE OF ended_at ON workflow_step_runs
WHEN OLD.ended_at IS NULL AND NEW.ended_at IS NOT NULL
BEGIN
  UPDATE approvals
  SET option_id = NEW.outcome, message = NEW.deliverable, answered_at = NEW.ended_at
  WHERE step_run_id = NEW.id AND answered_at IS NULL;
END;
-- +goose StatementEnd

-- Gates already waiting when the database is upgraded.
INSERT INTO approvals (run_id, step_run_id, task_id, title, detail)
SELECT sr.run_id, sr.id, r.task_id, s.name, sr.input
FROM workflow_step_runs sr
JOIN workflow_runs r ON r.id = sr.run_id
JOIN workflow_steps s ON s.id = sr.step_id
WHERE sr.ended_at IS NULL AND s.kind = 'gate'
  AND r.state NOT IN ('done', 'failed', 'cancelled');

-- +goose Down
DROP TRIGGER approvals_answer_gate;
DROP TRIGGER approvals_open_gate;
DROP INDEX approvals_open;
DROP TABLE approvals;
