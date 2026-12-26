package models

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
)

var RunnerName = regexp.MustCompile(`^houston-runner-\d+$`)

func ClaimNext(ctx context.Context, tx *db.Tx, runner string, now time.Time) (*Started, error) {
	q := New(tx)
	cleaning, err := q.RegistryCleaning(ctx, sql.NullTime{Time: now.Add(-RegistryCleanupStale), Valid: true})
	if err != nil || cleaning {
		return nil, err
	}
	if updating, err := q.UpdateRunning(ctx); err != nil || updating {
		return nil, err
	}
	stale, err := q.StaleInFlight(ctx, now.Add(-StaleAfter))
	if err != nil {
		return nil, err
	}
	tookOver := map[int64]int64{}
	var cleanUp []int64
	var abandonedGo []int64
	for _, d := range stale {
		n, err := q.ReturnToQueue(ctx, ReturnToQueueParams{Now: now, ID: d.ID})
		if err != nil {
			return nil, err
		}
		if n == 1 {
			continue
		}
		id, finishedGo, err := abandon(ctx, q, d, now)
		if err != nil {
			return nil, err
		}
		tookOver[d.ProjectID] = d.Number
		if id != 0 {
			cleanUp = append(cleanUp, id)
		}
		if finishedGo {
			abandonedGo = append(abandonedGo, d.ProjectID)
		}
	}
	candidate, err := q.NextQueued(ctx, sql.NullTime{Time: now.UTC(), Valid: true})
	if errors.Is(err, sql.ErrNoRows) {
		if cleanUp != nil || abandonedGo != nil {
			return &Started{CleanUp: cleanUp, AbandonedGo: abandonedGo}, nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	project, err := q.ProjectByID(ctx, candidate.ProjectID)
	if err != nil {
		return nil, err
	}
	generation := project.DataGeneration
	if candidate.Restore() {
		generation++
	}
	token := NewToken()
	n, err := q.ClaimQueued(ctx, ClaimQueuedParams{Runner: runner, TokenDigest: Digest(token), Generation: generation, Now: now, ID: candidate.ID})
	if err != nil || n != 1 {
		return nil, err
	}
	d, err := q.DeployByID(ctx, candidate.ID)
	if err != nil {
		return nil, err
	}
	if _, err := SettleCopy(ctx, q, d, now); err != nil {
		return nil, err
	}
	took := tookOver[d.ProjectID]
	if took == 0 && hasRequeueMarker(d.Log) {
		took = d.Number
	}
	return &Started{Deploy: d, Project: project, Token: token, TookOver: took, CleanUp: cleanUp, AbandonedGo: abandonedGo}, nil
}

const requeuedLogPrefix = "requeued: "

func hasRequeueMarker(log string) bool {
	return strings.Contains(log, requeuedLogPrefix)
}

func withoutRequeueMarker(log string) string {
	for {
		i := strings.Index(log, requeuedLogPrefix)
		if i < 0 {
			return log
		}
		rest := log[i:]
		if n := strings.IndexByte(rest, '\n'); n >= 0 {
			log = log[:i] + rest[n+1:]
			continue
		}
		return log[:i]
	}
}
