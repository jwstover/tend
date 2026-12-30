-- +goose Up
-- Agent sessions the daemon runs over ACP (tend task #332). agent is ''
-- for every other session: one tend launched in tmux, a workflow step, or
-- one another program hosts.
ALTER TABLE agent_sessions ADD COLUMN agent TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_sessions ADD COLUMN model TEXT NOT NULL DEFAULT '';        -- as the agent last confirmed
ALTER TABLE agent_sessions ADD COLUMN mode TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_sessions ADD COLUMN started_by TEXT NOT NULL DEFAULT '';   -- paired device; '' = this machine
ALTER TABLE agent_sessions ADD COLUMN holder TEXT NOT NULL DEFAULT '';       -- request id of its holder; '' = none running
ALTER TABLE agent_sessions ADD COLUMN log_offset INTEGER NOT NULL DEFAULT 0; -- how far the holder's log has been applied
ALTER TABLE agent_sessions ADD COLUMN error TEXT NOT NULL DEFAULT '';        -- why it last stopped, if not asked to
ALTER TABLE agent_sessions ADD COLUMN prompted INTEGER NOT NULL DEFAULT 0;   -- the agent has taken a prompt
ALTER TABLE agent_sessions ADD COLUMN unrecapped INTEGER NOT NULL DEFAULT 0; -- turns since the last recap
ALTER TABLE agent_sessions ADD COLUMN ending INTEGER NOT NULL DEFAULT 0;     -- session.stop was asked
ALTER TABLE agent_sessions ADD COLUMN start_request TEXT NOT NULL DEFAULT ''; -- the session.start that made it

CREATE UNIQUE INDEX agent_sessions_start_request ON agent_sessions(start_request) WHERE start_request != '';

-- A prompt accepted and on its way to the agent. It is queued until the
-- holder's log shows the agent was sent it, and then taken until the turn
-- ends, so that it is sent once whatever stops in between.
CREATE TABLE session_prompts (
  id         INTEGER PRIMARY KEY,
  session_id INTEGER NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
  device_id  TEXT NOT NULL DEFAULT '',
  request_id TEXT NOT NULL,
  body       TEXT NOT NULL,
  state      TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'taken', 'done', 'failed')),
  cancel     INTEGER NOT NULL DEFAULT 0,  -- session.interrupt was asked
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  UNIQUE (device_id, request_id)
);

CREATE INDEX session_prompts_open ON session_prompts(session_id) WHERE state IN ('queued', 'taken');

-- A tool permission an agent asked for. Workflow gates are in approvals;
-- the API shows both as approvals.
CREATE TABLE session_permissions (
  id          INTEGER PRIMARY KEY,
  session_id  INTEGER NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
  holder      TEXT NOT NULL,               -- the agent process that asked
  rpc_id      TEXT NOT NULL,               -- its JSON-RPC id, unique for that process only
  title       TEXT NOT NULL,
  detail      TEXT NOT NULL DEFAULT '',    -- the tool call
  options     TEXT NOT NULL DEFAULT '[]',  -- JSON: [{id, label}]
  option_id   TEXT NOT NULL DEFAULT '',    -- the answer; '' while open, 'cancelled' if withdrawn
  device_id   TEXT NOT NULL DEFAULT '',
  created_at  TEXT NOT NULL DEFAULT (datetime('now')),
  answered_at TEXT,
  UNIQUE (holder, rpc_id)
);

CREATE INDEX session_permissions_open ON session_permissions(session_id) WHERE answered_at IS NULL;

-- +goose Down
DROP INDEX session_permissions_open;
DROP TABLE session_permissions;
DROP INDEX session_prompts_open;
DROP TABLE session_prompts;
DROP INDEX agent_sessions_start_request;
ALTER TABLE agent_sessions DROP COLUMN start_request;
ALTER TABLE agent_sessions DROP COLUMN ending;
ALTER TABLE agent_sessions DROP COLUMN unrecapped;
ALTER TABLE agent_sessions DROP COLUMN prompted;
ALTER TABLE agent_sessions DROP COLUMN error;
ALTER TABLE agent_sessions DROP COLUMN log_offset;
ALTER TABLE agent_sessions DROP COLUMN holder;
ALTER TABLE agent_sessions DROP COLUMN started_by;
ALTER TABLE agent_sessions DROP COLUMN mode;
ALTER TABLE agent_sessions DROP COLUMN model;
ALTER TABLE agent_sessions DROP COLUMN agent;
