-- name: ProjectByName :one
SELECT * FROM projects WHERE name = ?;

-- name: ProjectByID :one
SELECT * FROM projects WHERE id = ?;

-- name: SaveSynced :one
INSERT INTO projects (name, app_service, services, domains, default_subdomain, cloudflare_auto_config, variables, health, port, deploy_rule, volumes, databases,
  keep_auto, keep_deploy, backup_schedule, maintenance_page, details, synced_at, updated_at)
VALUES (@name, @app_service, @services, @domains, @default_subdomain, @cloudflare_auto_config, @variables, @health, @port, @deploy_rule, @volumes, @databases,
  @keep_auto, @keep_deploy, @backup_schedule, @maintenance_page, @details, @now, @now)
ON CONFLICT (name) DO UPDATE SET app_service = excluded.app_service, services = excluded.services,
  variables = excluded.variables, health = excluded.health, port = excluded.port,
  deploy_rule = excluded.deploy_rule, volumes = excluded.volumes, databases = excluded.databases,
  keep_auto = excluded.keep_auto, keep_deploy = excluded.keep_deploy, backup_schedule = excluded.backup_schedule,
  maintenance_page = excluded.maintenance_page, details = excluded.details, synced_at = excluded.synced_at,
  updated_at = excluded.updated_at
RETURNING *;

-- name: SetDomainStates :exec
UPDATE projects SET domain_states = ?, updated_at = ? WHERE id = ?;

-- name: SetDomainStatesAndInitialized :exec
UPDATE projects SET domain_states = ?, dns_initialized = ?, updated_at = ? WHERE id = ?;

-- name: MarkDNSInitialized :exec
UPDATE projects SET dns_initialized = 1, updated_at = ? WHERE id = ?;

-- name: ProjectsNeedingDNSInit :many
SELECT * FROM projects
WHERE dns_initialized = 0
  AND id IN (SELECT project_id FROM deploys WHERE status = 'go' OR switched_at IS NOT NULL)
  AND id NOT IN (SELECT project_id FROM project_deletions WHERE project_id IS NOT NULL
    AND (status IN ('queued', 'running') OR (status = 'no_go' AND removing_at IS NOT NULL)))
  AND id NOT IN (SELECT project_id FROM project_copies WHERE project_id IS NOT NULL
    AND status != 'go' AND handed_over_at IS NULL)
ORDER BY id;

-- name: TakeDomainLease :execrows
UPDATE projects
SET domain_lease_token = @token, domain_lease_expires_at = @expires_at
WHERE id = @id AND (domain_lease_token = '' OR domain_lease_expires_at IS NULL OR domain_lease_expires_at <= @now);

-- name: ReleaseDomainLease :exec
UPDATE projects
SET domain_lease_token = '', domain_lease_expires_at = NULL
WHERE id = @id AND domain_lease_token = @token;

-- name: HasActiveDomainLease :one
SELECT EXISTS (
  SELECT 1 FROM projects
  WHERE id = @id AND domain_lease_token != '' AND domain_lease_expires_at IS NOT NULL AND domain_lease_expires_at > @now
) AS leased;

-- name: SetDomains :one
UPDATE projects SET domains = ?, default_subdomain = ?, cloudflare_auto_config = ?, domain_states = ?, updated_at = ? WHERE id = ? RETURNING *;

-- name: MoveGenerationForward :execrows
UPDATE projects SET data_generation = @generation, updated_at = @now WHERE id = @id AND data_generation < @generation;

-- name: ProjectHostNames :many
SELECT name FROM project_hosts WHERE project_id = ? ORDER BY name;

-- name: ReleaseProjectHosts :exec
DELETE FROM project_hosts WHERE project_id = @project_id AND name NOT IN (sqlc.slice('keep'));

-- name: ClaimProjectHost :exec
INSERT INTO project_hosts (project_id, name) VALUES (?, ?);

-- name: ProjectHostOwner :one
SELECT project_hosts.name, projects.name AS project FROM project_hosts JOIN projects ON projects.id = project_hosts.project_id
WHERE projects.name != @project AND project_hosts.name IN (sqlc.slice('names')) ORDER BY project_hosts.name LIMIT 1;

-- name: ProjectSecrets :many
SELECT key, value FROM secrets WHERE project_id = ? ORDER BY key;

-- name: CreateSecret :exec
INSERT INTO secrets (project_id, key, value) VALUES (?, ?, ?);

-- name: ProjectsInMaintenance :many
SELECT * FROM projects WHERE maintenance_since IS NOT NULL
  AND id NOT IN (SELECT project_id FROM project_deletions WHERE project_id IS NOT NULL AND removing_at IS NOT NULL AND status != 'go')
ORDER BY name;

-- name: MarkWebhookVerified :exec
UPDATE projects SET webhook_verified_at = ? WHERE id = ? AND webhook_verified_at IS NULL;

-- name: Projects :many
SELECT * FROM projects ORDER BY name;

-- name: ProjectExists :one
SELECT EXISTS (SELECT 1 FROM projects WHERE name = ?) AS found;

-- name: ProjectSecretRows :many
SELECT key, value, updated_at FROM secrets WHERE project_id = ?;

-- name: ProjectVolumeRows :many
SELECT project_volumes.name, project_volumes.placed_at, storage_locations.name AS location
FROM project_volumes LEFT JOIN storage_locations ON storage_locations.id = project_volumes.location_id
WHERE project_volumes.project_id = ?;

-- name: SetTimeZone :exec
UPDATE installations SET time_zone = ?, updated_at = ? WHERE id = 1;

-- name: SaveSecret :exec
INSERT INTO secrets (project_id, key, value, updated_at) VALUES (@project_id, @key, @value, @now)
ON CONFLICT (project_id, key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at;

-- name: DeleteSecret :exec
DELETE FROM secrets WHERE project_id = ? AND key = ?;

-- name: RotateWebhookSecret :one
UPDATE projects SET webhook_secret = ?, webhook_verified_at = NULL, updated_at = ? WHERE id = ? RETURNING *;

-- name: SetMaintenance :exec
UPDATE projects SET maintenance_since = ?, maintenance_by = ?, maintenance_message = ?, updated_at = ? WHERE id = ?;

-- name: SetBackupLocation :exec
UPDATE projects SET backup_location_id = ?, updated_at = ? WHERE id = ?;

-- name: SetVolumeLocation :exec
UPDATE project_volumes SET location_id = ?, updated_at = ? WHERE id = ?;

-- name: StorageLocationByName :one
SELECT * FROM storage_locations WHERE name = ?;

-- name: MakeDefaultLocation :exec
UPDATE storage_locations SET is_default = (id = @id), updated_at = @now;

-- name: SetChecked :exec
UPDATE projects SET seen_refs = ?, last_checked_at = ?, last_check_error = ?, updated_at = ? WHERE id = ?;

-- name: SetCheckError :exec
UPDATE projects SET last_check_error = ?, last_checked_at = ?, updated_at = ? WHERE id = ?;

-- name: PolledProjects :many
SELECT id FROM projects WHERE webhook_verified_at IS NOT NULL AND repo_url != '' ORDER BY id;

-- name: SetRepo :exec
UPDATE projects SET repo_url = ?, branch = ?, compose_path = ?, deploy_key_private = ?, deploy_key_public = ?, webhook_secret = ?, updated_at = ?
WHERE id = ?;

-- name: MoveRepo :exec
UPDATE projects SET repo_url = ?, last_check_error = '', updated_at = ? WHERE id = ?;
