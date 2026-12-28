-- +goose Up
-- Every change asked of the daemon, saved before it acts (tend task #328),
-- so a repeat gets the first result and a crash never does something twice.
-- A finished row is deleted after 30 days.
CREATE TABLE api_requests (
  device_id   TEXT NOT NULL DEFAULT '',   -- paired device that sent it (tend task #341); '' = this machine
  request_id  TEXT NOT NULL,              -- chosen by the client
  method      TEXT NOT NULL,
  params      TEXT NOT NULL,              -- canonical JSON
  state       TEXT NOT NULL DEFAULT 'pending'
    CHECK (state IN ('pending', 'done', 'refused', 'outcome_unknown')),
  result      TEXT NOT NULL DEFAULT '',   -- JSON: the result, or the error
  created_at  TEXT NOT NULL DEFAULT (datetime('now')),
  finished_at TEXT,
  -- Per device, so one device's id cannot fetch another's result.
  PRIMARY KEY (device_id, request_id)
);

CREATE INDEX api_requests_finished ON api_requests(finished_at);

-- +goose Down
DROP INDEX api_requests_finished;
DROP TABLE api_requests;
