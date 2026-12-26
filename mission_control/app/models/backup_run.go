package models

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/scttymn/gantry/db"
)

var ErrBusy = errors.New("the project is already backing up")

func ClaimRun(ctx context.Context, tx *db.Tx, run BackupRun, now time.Time) (string, error) {
	q := New(tx)
	if updating, err := q.UpdateRunning(ctx); err != nil || updating {
		if err == nil {
			err = ErrBusy
		}
		return "", err
	}
	stale, err := q.StaleRunning(ctx, StaleRunningParams{ProjectID: run.ProjectID, HeartbeatAt: now.Add(-BackupStaleAfter)})
	if err != nil {
		return "", err
	}
	for _, s := range stale {
		if err := q.AbandonRun(ctx, AbandonRunParams{ID: s.ID, Now: sql.NullTime{Time: now, Valid: true}, Error: s.StaleError()}); err != nil {
			return "", err
		}
	}
	other, err := q.OtherRunning(ctx, OtherRunningParams{ProjectID: run.ProjectID, ID: run.ID})
	if err != nil {
		return "", err
	}
	if other {
		return "", ErrBusy
	}
	if run.Reason != "restore" {
		underway, err := q.RestoreUnderway(ctx, run.ProjectID)
		if err != nil {
			return "", err
		}
		if underway {
			return "", ErrBusy
		}
	}
	token := NewToken()
	n, err := q.ClaimRun(ctx, ClaimRunParams{TokenDigest: Digest(token), Now: now, ID: run.ID})
	if db.IsUnique(err) {
		return "", ErrBusy
	}
	if err != nil || n != 1 {
		return "", err
	}
	return token, nil
}
