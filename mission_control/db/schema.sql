CREATE TABLE api_tokens (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE CHECK (length(name) BETWEEN 1 AND 50),
  token_digest TEXT NOT NULL UNIQUE,
  last_used_at DATETIME,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE auth_identities (
  provider text NOT NULL,
  subject text NOT NULL,
  user_id bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  email_address text NOT NULL DEFAULT '',
  password_digest text NOT NULL DEFAULT '',
  verified_at bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (provider, subject),
  UNIQUE (provider, user_id),
  CHECK (provider <> 'email' OR subject = email_address),
  CHECK (provider = 'email' OR password_digest = '')
);
CREATE TABLE backup_runs (
  id INTEGER PRIMARY KEY,
  project_id INTEGER NOT NULL REFERENCES projects (id),
  location_id INTEGER NOT NULL REFERENCES storage_locations (id),
  operation TEXT NOT NULL DEFAULT 'backup' CHECK (operation IN ('backup', 'restore')),
  kind TEXT NOT NULL CHECK (kind IN ('auto', 'deploy', 'restore', 'final')),
  reason TEXT NOT NULL CHECK (reason IN ('schedule', 'manual', 'deploy', 'restore', 'delete', 'copy')),
  status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'go', 'no_go', 'skipped')),
  deploy_number INTEGER,
  scheduled_for TEXT,
  sha TEXT NOT NULL DEFAULT '',
  snapshot_id TEXT NOT NULL DEFAULT '',
  source_snapshot_id TEXT NOT NULL DEFAULT '',
  bytes INTEGER,
  found TEXT NOT NULL DEFAULT '{}',
  error TEXT NOT NULL DEFAULT '' CHECK (length(error) <= 4000),
  log TEXT NOT NULL DEFAULT '',
  token_digest TEXT NOT NULL DEFAULT '',
  heartbeat_at DATETIME NOT NULL,
  started_at DATETIME,
  finished_at DATETIME,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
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
CREATE TABLE installations (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  base_domain TEXT NOT NULL DEFAULT '',
  time_zone TEXT NOT NULL DEFAULT 'UTC',
  dns_mode TEXT NOT NULL DEFAULT '',
  port_open BOOLEAN NOT NULL DEFAULT TRUE,
  cloudflare_account_id TEXT NOT NULL DEFAULT '',
  cloudflare_zone_id TEXT NOT NULL DEFAULT '',
  cloudflare_api_token TEXT NOT NULL DEFAULT '',
  cloudflare_connected_at DATETIME,
  tunnel_id TEXT NOT NULL DEFAULT '',
  tunnel_token TEXT NOT NULL DEFAULT '',
  latest_release TEXT NOT NULL DEFAULT '',
  latest_release_url TEXT NOT NULL DEFAULT '',
  latest_release_checked_at DATETIME,
  registry_cleanup_since DATETIME,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE project_copies (
  id INTEGER PRIMARY KEY,
  project_id INTEGER REFERENCES projects (id) ON DELETE SET NULL,
  from_project_id INTEGER REFERENCES projects (id) ON DELETE SET NULL,
  deploy_id INTEGER REFERENCES deploys (id) ON DELETE SET NULL,
  snapshot_run_id INTEGER REFERENCES backup_runs (id) ON DELETE SET NULL,
  from_name TEXT NOT NULL,
  to_name TEXT NOT NULL,
  sha TEXT NOT NULL,
  requested_by TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'go', 'no_go')),
  error TEXT NOT NULL DEFAULT '' CHECK (length(error) <= 4000),
  log TEXT NOT NULL DEFAULT '',
  handed_over TEXT NOT NULL DEFAULT '[]',
  handed_over_at DATETIME,
  undone_at DATETIME,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
, forced_default_subdomain INTEGER NOT NULL DEFAULT 0);
CREATE TABLE project_deletions (
  id INTEGER PRIMARY KEY,
  project_id INTEGER REFERENCES projects (id) ON DELETE SET NULL,
  name TEXT NOT NULL,
  repo_url TEXT NOT NULL DEFAULT '',
  requested_by TEXT NOT NULL,
  delete_backups BOOLEAN NOT NULL DEFAULT FALSE,
  status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'go', 'no_go')),
  step TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '' CHECK (length(error) <= 4000),
  log TEXT NOT NULL DEFAULT '',
  snapshot_id TEXT NOT NULL DEFAULT '',
  snapshot_location_id INTEGER REFERENCES storage_locations (id),
  heartbeat_at DATETIME NOT NULL,
  started_at DATETIME,
  removing_at DATETIME,
  finished_at DATETIME,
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
, default_subdomain INTEGER NOT NULL DEFAULT 1, cloudflare_auto_config INTEGER NOT NULL DEFAULT 1, domain_lease_token TEXT NOT NULL DEFAULT '', domain_lease_expires_at DATETIME, dns_initialized INTEGER NOT NULL DEFAULT 0);
CREATE TABLE repo_links (
  id INTEGER PRIMARY KEY,
  repo_url TEXT NOT NULL,
  branch TEXT NOT NULL DEFAULT 'main',
  compose_path TEXT NOT NULL DEFAULT 'compose.yml',
  deploy_key_private TEXT NOT NULL,
  deploy_key_public TEXT NOT NULL,
  webhook_secret TEXT NOT NULL DEFAULT '',
  preview TEXT,
  preview_sha TEXT NOT NULL DEFAULT '',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE runners (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  last_seen_at DATETIME NOT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE secrets (
  id INTEGER PRIMARY KEY,
  project_id INTEGER NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
  key TEXT NOT NULL,
  value TEXT NOT NULL DEFAULT '',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE (project_id, key)
);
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
CREATE TABLE sessions (
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  token_digest TEXT NOT NULL UNIQUE,
  ip_address TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  bound_to TEXT NOT NULL DEFAULT '',
  created_at DATETIME NOT NULL,
  last_seen_at DATETIME NOT NULL
);
CREATE TABLE setup_codes (
  id INTEGER PRIMARY KEY,
  code_digest TEXT NOT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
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
CREATE TABLE users (
  id INTEGER PRIMARY KEY,
  email_address TEXT UNIQUE,
  password_digest TEXT,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX backup_runs_location ON backup_runs (location_id);
CREATE UNIQUE INDEX backup_runs_one_per_deploy ON backup_runs (project_id, deploy_number) WHERE reason = 'deploy';
CREATE UNIQUE INDEX backup_runs_one_queued_manual ON backup_runs (project_id) WHERE status = 'queued' AND reason = 'manual';
CREATE UNIQUE INDEX backup_runs_one_restore_per_deploy ON backup_runs (project_id, deploy_number) WHERE operation = 'restore';
CREATE UNIQUE INDEX backup_runs_one_running ON backup_runs (project_id) WHERE status = 'running';
CREATE UNIQUE INDEX backup_runs_one_safety_snapshot_per_restore ON backup_runs (project_id, deploy_number) WHERE operation = 'backup' AND reason = 'restore';
CREATE UNIQUE INDEX backup_runs_one_scheduled_per_day ON backup_runs (project_id, scheduled_for) WHERE scheduled_for IS NOT NULL;
CREATE INDEX backup_runs_project_created ON backup_runs (project_id, created_at);
CREATE UNIQUE INDEX deploys_one_in_flight ON deploys (project_id) WHERE status = 'in_flight';
CREATE UNIQUE INDEX deploys_one_queued ON deploys (project_id) WHERE status = 'queued';
CREATE INDEX project_copies_from_name ON project_copies (from_name);
CREATE UNIQUE INDEX project_copies_one_active ON project_copies (from_project_id) WHERE status IN ('queued', 'running');
CREATE INDEX project_copies_project ON project_copies (project_id);
CREATE INDEX project_deletions_name ON project_deletions (name);
CREATE UNIQUE INDEX project_deletions_one_active ON project_deletions (project_id) WHERE status IN ('queued', 'running');
CREATE INDEX project_deletions_project ON project_deletions (project_id);
CREATE INDEX project_hosts_project_id ON project_hosts (project_id);
CREATE UNIQUE INDEX server_updates_one_running ON server_updates (status) WHERE status = 'running';
CREATE INDEX sessions_user ON sessions (user_id);
CREATE TRIGGER users_email_added_by_old_version AFTER INSERT ON users WHEN NEW.email_address IS NOT NULL
BEGIN
  INSERT INTO auth_identities (provider, subject, user_id, email_address, password_digest, verified_at)
  VALUES ('email', NEW.email_address, NEW.id, NEW.email_address, COALESCE(NEW.password_digest, ''), unixepoch());
END;
CREATE TRIGGER users_email_changed_by_old_version AFTER UPDATE OF email_address, password_digest ON users WHEN NEW.email_address IS NOT NULL
BEGIN
  UPDATE auth_identities SET
    subject = CASE WHEN NEW.email_address IS NOT OLD.email_address THEN NEW.email_address ELSE subject END,
    email_address = CASE WHEN NEW.email_address IS NOT OLD.email_address THEN NEW.email_address ELSE email_address END,
    password_digest = CASE WHEN NEW.password_digest IS NOT OLD.password_digest THEN COALESCE(NEW.password_digest, '') ELSE password_digest END
  WHERE provider = 'email' AND user_id = NEW.id;
END;
