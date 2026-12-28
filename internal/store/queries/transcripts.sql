-- name: GetHolderTranscript :one
SELECT t.holder, t.session_id, t.position, t.done, t.generation, s.transcript_size, s.start_request
FROM session_transcripts t JOIN agent_sessions s ON s.id = t.session_id
WHERE t.holder = ?;

-- name: GetSessionTranscript :one
SELECT id, start_request, transcript_size, holder, status FROM agent_sessions WHERE id = ?;

-- name: ListUnfinishedTranscripts :many
SELECT holder FROM session_transcripts WHERE session_id = ? AND done = 0 ORDER BY rowid;

-- name: ListAllUnfinishedTranscripts :many
SELECT holder FROM session_transcripts WHERE done = 0 ORDER BY rowid;

-- name: ListTranscriptSessions :many
SELECT id, start_request FROM agent_sessions WHERE agent != '';

-- name: SetTranscriptPosition :execrows
UPDATE session_transcripts SET position = ?, done = ? WHERE holder = ? AND session_id = ?;

-- name: SetTranscriptSize :exec
UPDATE agent_sessions SET transcript_size = ? WHERE id = ?;

-- name: GetSessionPromptDevice :one
SELECT device_id FROM session_prompts WHERE id = ? AND session_id = ?;
