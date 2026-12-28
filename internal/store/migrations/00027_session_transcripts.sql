-- +goose Up
-- Where each agent's log stands in its session's transcript (tend task #333).
-- A row outlives agent_sessions.holder, which is cleared before the log has
-- been read to its end: position is how far its items are saved, and done
-- that the whole log is.
CREATE TABLE session_transcripts (
  holder     TEXT PRIMARY KEY,
  session_id INTEGER NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
  position   INTEGER NOT NULL DEFAULT 0,
  done       INTEGER NOT NULL DEFAULT 0,
  -- A request carried out again names its holder again, after the first
  -- one's log is saved and gone. This tells their items' ids apart.
  generation INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX session_transcripts_session ON session_transcripts(session_id);

-- How much of the session's transcript file is committed. A reader is given
-- no more, and a writer drops what is past it.
ALTER TABLE agent_sessions ADD COLUMN transcript_size INTEGER NOT NULL DEFAULT 0;

INSERT INTO session_transcripts (holder, session_id)
SELECT holder, id FROM agent_sessions WHERE holder != '';

-- +goose StatementBegin
CREATE TRIGGER session_transcripts_new AFTER INSERT ON agent_sessions
WHEN NEW.holder != ''
BEGIN
  INSERT INTO session_transcripts (holder, session_id) VALUES (NEW.holder, NEW.id)
  ON CONFLICT (holder) DO UPDATE SET position = 0, done = 0, generation = generation + 1 WHERE done = 1;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER session_transcripts_held AFTER UPDATE OF holder ON agent_sessions
WHEN NEW.holder != ''
BEGIN
  INSERT INTO session_transcripts (holder, session_id) VALUES (NEW.holder, NEW.id)
  ON CONFLICT (holder) DO UPDATE SET position = 0, done = 0, generation = generation + 1 WHERE done = 1;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER session_transcripts_held;
DROP TRIGGER session_transcripts_new;
ALTER TABLE agent_sessions DROP COLUMN transcript_size;
DROP TABLE session_transcripts;
