-- migrate:up
CREATE TABLE server_updates (
  id INTEGER PRIMARY KEY,
  to_version TEXT NOT NULL,
  from_version TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'go', 'rolled_back', 'no_go')),
  step TEXT NOT NULL DEFAULT '',
  log TEXT NOT NULL DEFAULT '',
  started_at DATETIME NOT NULL,
  finished_at DATETIME,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX server_updates_one_running ON server_updates (status) WHERE status = 'running';

-- migrate:down
DROP TABLE server_updates;
