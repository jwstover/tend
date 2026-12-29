-- Sessions the daemon runs over ACP (migration 00026).

-- name: CreateAgentSession :one
INSERT INTO agent_sessions (task_id, external_id, cwd, label, tmux_session, agent, model, mode,
  started_by, holder, log_offset, start_request, status, workflow_step_run_id, status_updated_at)
VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, strftime('%Y-%m-%d %H:%M:%f', 'now'))
RETURNING *;

-- name: GetAgentSession :one
SELECT * FROM agent_sessions WHERE id = ?;

-- name: GetAgentSessionByStartRequest :one
SELECT * FROM agent_sessions WHERE start_request = ?;

-- name: ListAllSessions :many
SELECT * FROM agent_sessions ORDER BY last_active_at DESC, id DESC;

-- name: ListHeldSessions :many
SELECT * FROM agent_sessions WHERE holder != '' ORDER BY id;

-- name: SetSessionHolder :execrows
-- A new holder reads its log from the start.
UPDATE agent_sessions
SET holder = ?, log_offset = 0, status = ?, error = '', ending = 0,
    status_updated_at = strftime('%Y-%m-%d %H:%M:%f', 'now'), last_active_at = datetime('now')
WHERE id = ? AND holder = '';

-- name: ReleaseSession :execrows
UPDATE agent_sessions
SET holder = '', log_offset = 0, status = ?, error = ?, ending = 0,
    status_updated_at = strftime('%Y-%m-%d %H:%M:%f', 'now'), last_active_at = datetime('now')
WHERE id = ? AND holder = ?;

-- name: CloseIdleSession :execrows
-- Releases a session only if nothing has arrived for it meanwhile.
UPDATE agent_sessions
SET holder = '', log_offset = 0, status = 'idle',
    status_updated_at = strftime('%Y-%m-%d %H:%M:%f', 'now')
WHERE agent_sessions.id = ? AND agent_sessions.holder = ? AND ending = 0
  AND NOT EXISTS (SELECT 1 FROM session_prompts p
                  WHERE p.session_id = agent_sessions.id AND p.state IN ('queued', 'taken'));

-- name: SetAgentSessionStatus :execrows
UPDATE agent_sessions
SET status = sqlc.arg(status), status_updated_at = strftime('%Y-%m-%d %H:%M:%f', 'now'),
    last_active_at = datetime('now')
WHERE id = sqlc.arg(id) AND status != sqlc.arg(status);

-- name: SetAgentSessionOptions :execrows
UPDATE agent_sessions SET model = sqlc.arg(model), mode = sqlc.arg(mode)
WHERE id = sqlc.arg(id) AND (model != sqlc.arg(model) OR mode != sqlc.arg(mode));

-- name: SetAgentSessionError :exec
UPDATE agent_sessions SET error = ? WHERE id = ?;

-- name: SetAgentSessionExternalID :exec
UPDATE agent_sessions SET external_id = ? WHERE id = ?;

-- name: SetSessionLogOffset :execrows
UPDATE agent_sessions SET log_offset = ? WHERE id = ? AND holder = ?;

-- name: MarkSessionPrompted :exec
UPDATE agent_sessions SET prompted = 1, last_active_at = datetime('now') WHERE id = ?;

-- name: MarkSessionTurn :exec
UPDATE agent_sessions SET unrecapped = unrecapped + 1, last_active_at = datetime('now') WHERE id = ?;

-- name: ClearSessionUnrecapped :exec
UPDATE agent_sessions SET unrecapped = 0 WHERE id = ?;

-- name: SetSessionLabelByID :exec
UPDATE agent_sessions SET label = ? WHERE id = ?;

-- name: EndSession :execrows
-- session.stop: a running one is wound down by its driver, a closed one
-- ends at once.
UPDATE agent_sessions
SET ending = CASE WHEN holder != '' THEN 1 ELSE 0 END,
    status = CASE WHEN holder != '' THEN status ELSE 'ended' END,
    status_updated_at = strftime('%Y-%m-%d %H:%M:%f', 'now')
WHERE id = ? AND agent != '';

-- name: InsertSessionPrompt :execrows
-- Only for the agent the caller saw, one unfinished prompt at a time.
INSERT INTO session_prompts (session_id, device_id, request_id, body)
SELECT s.id, sqlc.arg(device_id), sqlc.arg(request_id), sqlc.arg(body)
FROM agent_sessions s
WHERE s.id = sqlc.arg(session_id) AND s.holder = sqlc.arg(holder) AND s.holder != '' AND s.ending = 0
  AND NOT EXISTS (SELECT 1 FROM session_prompts p
                  WHERE p.session_id = s.id AND p.state IN ('queued', 'taken'));

-- name: GetSessionPromptByRequest :one
SELECT * FROM session_prompts WHERE device_id = ? AND request_id = ?;

-- name: GetOpenSessionPrompt :one
SELECT * FROM session_prompts
WHERE session_id = ? AND state IN ('queued', 'taken') ORDER BY id LIMIT 1;

-- name: SetSessionPromptState :execrows
UPDATE session_prompts SET state = sqlc.arg(state)
WHERE id = sqlc.arg(id) AND state IN ('queued', 'taken') AND state != sqlc.arg(state);

-- name: CancelSessionPrompts :exec
-- A prompt the agent has not been sent is dropped; one it has is marked
-- for the driver to interrupt.
UPDATE session_prompts
SET state = CASE state WHEN 'queued' THEN 'failed' ELSE state END, cancel = 1
WHERE session_id = ? AND state IN ('queued', 'taken');

-- name: IdleUnpromptedSession :exec
-- After a queued prompt is dropped there may be nothing left to do.
UPDATE agent_sessions
SET status = 'idle', status_updated_at = strftime('%Y-%m-%d %H:%M:%f', 'now')
WHERE agent_sessions.id = ? AND agent_sessions.status = 'working'
  AND NOT EXISTS (SELECT 1 FROM session_prompts p
                  WHERE p.session_id = agent_sessions.id AND p.state IN ('queued', 'taken'));

-- name: FailSessionPrompts :exec
UPDATE session_prompts
SET state = CASE state WHEN 'taken' THEN 'done' ELSE 'failed' END
WHERE session_id = ? AND state IN ('queued', 'taken');

-- name: InsertSessionPermission :execrows
INSERT INTO session_permissions (session_id, holder, rpc_id, title, detail, options)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (holder, rpc_id) DO NOTHING;

-- name: GetSessionPermission :one
SELECT * FROM session_permissions WHERE id = ?;

-- name: GetSessionPermissionByRPC :one
SELECT * FROM session_permissions WHERE holder = ? AND rpc_id = ?;

-- name: ListOpenSessionPermissions :many
SELECT * FROM session_permissions
WHERE answered_at IS NULL AND (sqlc.arg(session_id) = 0 OR session_id = sqlc.arg(session_id))
ORDER BY id;

-- name: AnswerSessionPermission :execrows
UPDATE session_permissions
SET option_id = ?, device_id = ?, answered_at = datetime('now')
WHERE id = ? AND answered_at IS NULL;

-- name: CancelSessionPermissions :exec
UPDATE session_permissions
SET option_id = 'cancelled', answered_at = datetime('now')
WHERE session_id = ? AND answered_at IS NULL;

-- Sessions that ran workflow steps (tend task #335).

-- name: ListStepRunSessions :many
SELECT * FROM agent_sessions WHERE workflow_step_run_id = ? ORDER BY id;

-- name: ListSessionPrompts :many
SELECT * FROM session_prompts WHERE session_id = ? ORDER BY id;

-- name: SetSessionPromptResult :exec
UPDATE session_prompts SET result = ? WHERE id = ?;

-- name: AdoptStepSession :execrows
-- A step session `claude -p` ran becomes one the daemon runs over ACP: the
-- same Claude session, which has had a prompt and so is resumed, with the
-- model and mode the step run has.
UPDATE agent_sessions SET agent = 'claude', prompted = 1,
    model = COALESCE((SELECT r.model FROM workflow_step_runs r WHERE r.id = agent_sessions.workflow_step_run_id), ''),
    mode = COALESCE((SELECT r.permission_mode FROM workflow_step_runs r WHERE r.id = agent_sessions.workflow_step_run_id), '')
WHERE agent_sessions.id = ? AND agent = '' AND workflow_step_run_id IS NOT NULL AND tmux_session = '' AND host = '';

-- name: SetStepSessionOptions :exec
-- What a step session with no agent running is resumed with.
UPDATE agent_sessions SET model = ?, mode = ?
WHERE id = ? AND holder = '' AND workflow_step_run_id IS NOT NULL;
