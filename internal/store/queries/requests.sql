-- name: InsertRequest :execrows
INSERT INTO api_requests (device_id, request_id, method, params, state, result, finished_at)
VALUES (
  sqlc.arg(device_id), sqlc.arg(request_id), sqlc.arg(method), sqlc.arg(params),
  sqlc.arg(state), sqlc.arg(result),
  CASE WHEN sqlc.arg(state) = 'pending' THEN NULL ELSE datetime('now') END
)
ON CONFLICT (device_id, request_id) DO NOTHING;

-- name: GetRequest :one
SELECT * FROM api_requests WHERE device_id = ? AND request_id = ?;

-- name: FinishRequest :execrows
UPDATE api_requests
SET state = ?, result = ?, finished_at = datetime('now')
WHERE device_id = ? AND request_id = ? AND state = 'pending';

-- name: ListUnfinishedRequests :many
SELECT * FROM api_requests WHERE state = 'pending' ORDER BY rowid;

-- name: PruneRequests :execrows
DELETE FROM api_requests WHERE finished_at < ?;
