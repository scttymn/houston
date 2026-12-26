package models

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
)

const NothingDeployed = "nothing deployed yet"

const BackupStaleAfter = 2 * time.Minute

type BackupArgs struct {
	RunID int64 `json:"run_id"`
}

type Enqueuer[A any] interface {
	EnqueueTx(ctx context.Context, tx *db.Tx, a A) (int64, error)
}

func RequestSnapshot(ctx context.Context, tx *db.Tx, jobs Enqueuer[BackupArgs], p Project, d Deploy, now time.Time) (BackupRun, error) {
	q := New(tx)
	reason := "deploy"
	if d.Restore() {
		reason = "restore"
	}
	if err := refuseWhileDeleting(ctx, q, p); err != nil {
		return BackupRun{}, err
	}
	served, err := q.ProjectHasServed(ctx, p.ID)
	if err != nil {
		return BackupRun{}, err
	}
	if !served {
		return BackupRun{}, Refused{NothingDeployed}
	}
	location, err := q.BackupLocationFor(ctx, p.BackupLocationID.Int64)
	if errors.Is(err, sql.ErrNoRows) {
		return BackupRun{}, Refused{"no backup storage yet (finish setup's storage step)"}
	}
	if err != nil {
		return BackupRun{}, err
	}
	number := sql.NullInt64{Int64: d.Number, Valid: true}
	run, err := q.DeploySnapshot(ctx, DeploySnapshotParams{ProjectID: p.ID, Reason: reason, DeployNumber: number})
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return run, err
	}
	run, err = q.CreateBackupRun(ctx, CreateBackupRunParams{ProjectID: p.ID, LocationID: location.ID, Operation: "backup", Kind: "deploy",
		Reason: reason, DeployNumber: number, HeartbeatAt: now})
	if err != nil {
		return BackupRun{}, err
	}
	_, err = jobs.EnqueueTx(ctx, tx, BackupArgs{RunID: run.ID})
	return run, err
}

func RequestRestoreData(ctx context.Context, tx *db.Tx, jobs Enqueuer[BackupArgs], d Deploy, now time.Time) (BackupRun, error) {
	q := New(tx)
	number := sql.NullInt64{Int64: d.Number, Valid: true}
	run, err := q.RestoreRun(ctx, RestoreRunParams{ProjectID: d.ProjectID, DeployNumber: number})
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return run, err
	}
	run, err = q.CreateBackupRun(ctx, CreateBackupRunParams{ProjectID: d.ProjectID, LocationID: d.SourceLocationID.Int64, Operation: "restore",
		Kind: "restore", Reason: "restore", DeployNumber: number, SourceSnapshotID: d.SourceSnapshotID, HeartbeatAt: now})
	if err != nil {
		return BackupRun{}, err
	}
	_, err = jobs.EnqueueTx(ctx, tx, BackupArgs{RunID: run.ID})
	return run, err
}

func (r BackupRun) Stale(now time.Time) bool {
	return r.Status == "running" && r.HeartbeatAt.Before(now.Add(-BackupStaleAfter))
}

func (r BackupRun) StaleError() string {
	return "Mission Control stopped during the backup (no word since " + r.HeartbeatAt.UTC().Format(time.RFC3339) + ")"
}

func WhereItIs(l StorageLocation) string {
	s := l.Settings.V
	switch l.Kind {
	case "nfs":
		return s["server"] + ":" + s["export"]
	case "local":
		return s["path"]
	case "s3":
		endpoint := strings.TrimSuffix(s["endpoint"], "/")
		if endpoint == "" {
			endpoint = "https://s3.amazonaws.com"
		}
		return "s3:" + endpoint + "/" + s["bucket"] + "/houston"
	case "b2":
		return "b2:" + s["bucket"] + ":houston"
	}
	return ""
}
