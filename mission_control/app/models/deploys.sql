-- name: DeployByID :one
SELECT * FROM deploys WHERE id = ?;

-- name: RestoreHolding :one
SELECT * FROM deploys WHERE project_id = @project_id AND kind = 'restore'
  AND (status = 'queued' OR (status = 'in_flight' AND heartbeat_at >= @since)) ORDER BY id LIMIT 1;

-- name: KeepRestoreSync :execrows
UPDATE deploys SET sync_payload = ? WHERE id = ? AND status = 'in_flight';

-- name: RestoreServing :one
SELECT * FROM deploys WHERE project_id = ? AND kind = 'restore' AND generation = ? AND sha = ?
ORDER BY sync_payload IS NULL, number DESC LIMIT 1;

-- name: MarkSwitched :exec
UPDATE deploys SET switched_at = ? WHERE id = ? AND switched_at IS NULL;

-- name: ProjectHasServed :one
SELECT EXISTS (SELECT 1 FROM deploys WHERE project_id = ? AND (status = 'go' OR switched_at IS NOT NULL)) AS served;

-- name: CreateDeploy :one
INSERT INTO deploys (project_id, number, kind, status, sha, ref, generation, token_digest, heartbeat_at, sync_payload)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING *;

-- name: DeployInFlight :one
SELECT * FROM deploys WHERE project_id = ? AND status = 'in_flight';

-- name: AbandonDeploy :exec
UPDATE deploys SET status = 'no_go', finished_at = @now, error = @error, updated_at = @now WHERE id = @id;

-- name: ReturnToQueue :execrows
UPDATE deploys SET status = 'queued',
  log = log || 'requeued: ' || runner || ' went silent before starting' || char(10),
  runner = '', token_digest = '', updated_at = @now
WHERE deploys.id = @id AND deploys.status = 'in_flight' AND deploys.kind = 'deploy' AND deploys.step = '' AND deploys.runner != ''
  AND instr(deploys.log, 'requeued: ') = 0
  AND NOT EXISTS (SELECT 1 FROM deploys w WHERE w.project_id = deploys.project_id AND w.status = 'queued');

-- name: NextDeployNumber :one
SELECT CAST(COALESCE(MAX(number), 0) + 1 AS INTEGER) AS next FROM deploys WHERE project_id = ?;

-- name: SaveProgress :one
UPDATE deploys SET step = ?, error = ?, proposed_name = ?, status = ?, finished_at = ?, heartbeat_at = ?, updated_at = ?
WHERE id = ? RETURNING *;

-- name: LogSize :one
SELECT CAST(length(CAST(log AS BLOB)) AS INTEGER) AS log_size FROM deploys WHERE id = ?;

-- name: AppendLog :exec
UPDATE deploys SET log = log || ? WHERE id = ?;

-- name: StaleInFlight :many
SELECT * FROM deploys WHERE status = 'in_flight' AND heartbeat_at < ? ORDER BY id;

-- name: NextQueued :one
SELECT * FROM deploys WHERE status = 'queued'
  AND project_id NOT IN (SELECT project_id FROM deploys WHERE status = 'in_flight')
  AND project_id NOT IN (SELECT project_id FROM project_deletions WHERE project_id IS NOT NULL
    AND (status IN ('queued', 'running') OR (status = 'no_go' AND removing_at IS NOT NULL)))
  AND project_id NOT IN (SELECT p.id FROM projects p WHERE p.domain_lease_token != '' AND p.domain_lease_expires_at IS NOT NULL AND p.domain_lease_expires_at > @now)
  AND project_id NOT IN (
    SELECT pc.project_id FROM project_copies pc
    JOIN projects src ON src.id = pc.from_project_id
    WHERE pc.project_id IS NOT NULL AND pc.status IN ('queued', 'running')
      AND src.domain_lease_token != '' AND src.domain_lease_expires_at IS NOT NULL AND src.domain_lease_expires_at > @now
  )
ORDER BY created_at, id LIMIT 1;

-- name: ClaimQueued :execrows
UPDATE deploys SET status = 'in_flight', runner = @runner, token_digest = @token_digest, generation = @generation,
  heartbeat_at = @now, updated_at = @now
WHERE id = @id AND status = 'queued';

-- name: SeeRunner :exec
INSERT INTO runners (name, last_seen_at, updated_at) VALUES (@name, @now, @now)
ON CONFLICT (name) DO UPDATE SET last_seen_at = excluded.last_seen_at, updated_at = excluded.updated_at;

-- name: DeploySummaries :many
SELECT id, project_id, number, kind, status, sha, ref, fresh, generation, step, error, CAST('' AS TEXT) AS log, runner, proposed_name,
  token_digest, heartbeat_at, finished_at, switched_at, source_location_id, source_snapshot_id, sync_payload, created_at, updated_at
FROM deploys WHERE project_id = ? ORDER BY number DESC LIMIT ? OFFSET ?;

-- name: RunningDeploySummary :one
SELECT id, project_id, number, kind, status, sha, ref, fresh, generation, step, error, CAST('' AS TEXT) AS log, runner, proposed_name,
  token_digest, heartbeat_at, finished_at, switched_at, source_location_id, source_snapshot_id, sync_payload, created_at, updated_at
FROM deploys WHERE project_id = ? AND (status = 'go' OR switched_at IS NOT NULL) ORDER BY number DESC LIMIT 1;

-- name: DeployByNumber :one
SELECT * FROM deploys WHERE project_id = ? AND number = ?;

-- name: LatestDeployByNumber :one
SELECT * FROM deploys WHERE project_id = ? ORDER BY number DESC LIMIT 1;

-- name: QueuedDeploy :one
SELECT * FROM deploys WHERE project_id = ? AND status = 'queued';

-- name: RequeueDeploy :one
UPDATE deploys SET sha = ?, ref = ?, fresh = ?, log = ?, updated_at = ? WHERE id = ? RETURNING *;

-- name: RestoreOrCopyUnderway :one
SELECT EXISTS (SELECT 1 FROM deploys WHERE project_id = ? AND kind IN ('restore', 'copy') AND status IN ('queued', 'in_flight')) AS underway;

-- name: BusyDeploy :one
SELECT * FROM deploys WHERE project_id = ? AND status IN ('queued', 'in_flight') ORDER BY number LIMIT 1;

-- name: CreateRestore :one
INSERT INTO deploys (project_id, number, kind, status, sha, ref, generation, heartbeat_at, source_snapshot_id, source_location_id)
VALUES (?, ?, 'restore', 'queued', ?, ?, ?, ?, ?, ?) RETURNING *;
