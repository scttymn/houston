-- name: DeployCount :one
SELECT count(*) FROM deploys WHERE project_id = ?;

-- name: RecentFailedCopyFrom :one
SELECT * FROM project_copies c WHERE c.from_project_id = @project_id AND c.status = 'no_go' AND c.handed_over_at IS NULL AND c.updated_at >= @since
  AND NOT EXISTS (SELECT 1 FROM project_copies later WHERE later.from_project_id = @project_id AND later.status = 'go' AND later.id > c.id)
ORDER BY c.id DESC LIMIT 1;

-- name: CopyWentTo :one
SELECT * FROM project_copies WHERE from_project_id = ? AND (status = 'go' OR (status = 'no_go' AND handed_over_at IS NOT NULL)) AND undone_at IS NULL AND project_id IS NOT NULL ORDER BY id DESC LIMIT 1;

-- name: CopyCameFrom :one
SELECT * FROM project_copies WHERE project_id = ? AND (status = 'go' OR (status = 'no_go' AND handed_over_at IS NOT NULL)) AND undone_at IS NULL AND from_project_id IS NOT NULL ORDER BY id DESC LIMIT 1;

-- name: LatestDeletion :one
SELECT * FROM project_deletions WHERE project_id = ? ORDER BY id DESC LIMIT 1;

-- name: LastGoBackup :one
SELECT * FROM backup_runs WHERE project_id = ? AND operation = 'backup' AND status = 'go' ORDER BY id DESC LIMIT 1;

-- name: LiveLocations :many
SELECT * FROM storage_locations WHERE acknowledged_at IS NOT NULL AND kind IN ('nfs', 'local') ORDER BY name;

-- name: SavedSecrets :many
SELECT * FROM secrets WHERE project_id = ? ORDER BY key;

-- name: UsedLocations :many
SELECT * FROM storage_locations WHERE acknowledged_at IS NOT NULL
  AND (id IN (SELECT runs.location_id FROM backup_runs runs WHERE runs.project_id = @project AND runs.operation = 'backup')
    OR id IN (SELECT gone.snapshot_location_id FROM project_deletions gone WHERE gone.name = @name AND gone.snapshot_location_id IS NOT NULL))
ORDER BY name;

-- name: ReadyLocations :many
SELECT * FROM storage_locations WHERE acknowledged_at IS NOT NULL ORDER BY name;
