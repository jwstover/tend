-- name: GetApproval :one
SELECT * FROM approvals WHERE id = ?;

-- name: ListOpenApprovals :many
-- Open means answerable: its run is parked at that very gate. run_id 0
-- lists every run's.
SELECT a.*
FROM approvals a
JOIN workflow_runs r ON r.id = a.run_id
WHERE a.answered_at IS NULL
  AND r.state = 'waiting_review'
  AND r.current_step_run_id = a.step_run_id
  AND (CAST(sqlc.arg(run_id) AS INTEGER) = 0 OR a.run_id = CAST(sqlc.arg(run_id) AS INTEGER))
ORDER BY a.id;

-- name: SetApprovalDevice :exec
UPDATE approvals SET device_id = ? WHERE id = ?;
