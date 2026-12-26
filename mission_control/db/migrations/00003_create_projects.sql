-- migrate:up
CREATE TABLE storage_locations (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL CHECK (kind IN ('nfs', 'local', 's3', 'b2')),
  settings TEXT NOT NULL DEFAULT '{}',
  credentials TEXT NOT NULL DEFAULT '',
  restic_password TEXT NOT NULL DEFAULT '',
  is_default BOOLEAN NOT NULL DEFAULT FALSE,
  acknowledged_at DATETIME,
  verified_at DATETIME,
  pruned_at DATETIME,
  prune_error TEXT NOT NULL DEFAULT '',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE projects (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  app_service TEXT NOT NULL,
  services TEXT NOT NULL DEFAULT '[]',
  domains TEXT NOT NULL DEFAULT '[]',
  domain_states TEXT NOT NULL DEFAULT '{}',
  variables TEXT NOT NULL DEFAULT '[]',
  volumes TEXT NOT NULL DEFAULT '[]',
  databases TEXT NOT NULL DEFAULT '[]',
  details TEXT NOT NULL DEFAULT '{}',
  deploy_rule TEXT NOT NULL DEFAULT '{}',
  health TEXT NOT NULL,
  port INTEGER NOT NULL,
  data_generation INTEGER NOT NULL DEFAULT 1,
  keep_auto INTEGER NOT NULL DEFAULT 14,
  keep_deploy INTEGER NOT NULL DEFAULT 10,
  backup_schedule TEXT NOT NULL DEFAULT 'daily 03:00',
  backup_location_id INTEGER REFERENCES storage_locations (id),
  repo_url TEXT NOT NULL DEFAULT '',
  branch TEXT NOT NULL DEFAULT '',
  compose_path TEXT NOT NULL DEFAULT '',
  deploy_key_private TEXT NOT NULL DEFAULT '',
  deploy_key_public TEXT NOT NULL DEFAULT '',
  webhook_secret TEXT NOT NULL DEFAULT '',
  webhook_verified_at DATETIME,
  seen_refs TEXT NOT NULL DEFAULT '{}',
  last_checked_at DATETIME,
  last_check_error TEXT NOT NULL DEFAULT '',
  maintenance_since DATETIME,
  maintenance_by TEXT NOT NULL DEFAULT '',
  maintenance_message TEXT NOT NULL DEFAULT '' CHECK (length(maintenance_message) <= 500),
  maintenance_page TEXT NOT NULL DEFAULT '',
  synced_at DATETIME,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE project_hosts (
  id INTEGER PRIMARY KEY,
  project_id INTEGER NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
  name TEXT NOT NULL UNIQUE,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX project_hosts_project_id ON project_hosts (project_id);

CREATE TABLE secrets (
  id INTEGER PRIMARY KEY,
  project_id INTEGER NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
  key TEXT NOT NULL,
  value TEXT NOT NULL DEFAULT '',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE (project_id, key)
);

CREATE TABLE deploys (
  id INTEGER PRIMARY KEY,
  project_id INTEGER NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
  number INTEGER NOT NULL,
  kind TEXT NOT NULL DEFAULT 'deploy' CHECK (kind IN ('deploy', 'restore', 'copy')),
  status TEXT NOT NULL DEFAULT 'in_flight' CHECK (status IN ('queued', 'in_flight', 'go', 'no_go', 'hold')),
  sha TEXT NOT NULL,
  ref TEXT NOT NULL,
  fresh BOOLEAN NOT NULL DEFAULT FALSE,
  generation INTEGER NOT NULL DEFAULT 1,
  step TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  log TEXT NOT NULL DEFAULT '',
  runner TEXT NOT NULL DEFAULT '',
  proposed_name TEXT NOT NULL DEFAULT '',
  token_digest TEXT NOT NULL DEFAULT '',
  heartbeat_at DATETIME NOT NULL,
  finished_at DATETIME,
  switched_at DATETIME,
  source_location_id INTEGER REFERENCES storage_locations (id),
  source_snapshot_id TEXT NOT NULL DEFAULT '',
  sync_payload TEXT,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE (project_id, number)
);
CREATE UNIQUE INDEX deploys_one_in_flight ON deploys (project_id) WHERE status = 'in_flight';
CREATE UNIQUE INDEX deploys_one_queued ON deploys (project_id) WHERE status = 'queued';

CREATE TABLE project_volumes (
  id INTEGER PRIMARY KEY,
  project_id INTEGER NOT NULL REFERENCES projects (id),
  name TEXT NOT NULL,
  location_id INTEGER REFERENCES storage_locations (id),
  placed_at DATETIME,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE (project_id, name)
);

CREATE TABLE runners (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  last_seen_at DATETIME NOT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- migrate:down
DROP TABLE runners;
DROP TABLE project_volumes;
DROP TABLE deploys;
DROP TABLE secrets;
DROP TABLE project_hosts;
DROP TABLE projects;
DROP TABLE storage_locations;
