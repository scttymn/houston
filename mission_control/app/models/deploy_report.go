package models

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
)

const (
	LogCap   = 4 << 20
	ChunkCap = 256 << 10
	Switched = "Clean up"

	truncated = "\n[log truncated: Houston keeps the first 4 MiB of a deploy's log]\n"
)

type Progress struct {
	Step, Log, Status, Error, ProposedName *string
}

type Reported struct {
	Deploy   Deploy
	Appended string
	Adopted  *Adopted
	CleanUp  int64
}

func Report(ctx context.Context, tx *db.Tx, d Deploy, p Progress, now time.Time) (Reported, error) {
	q := New(tx)
	set := func(field *string, v *string) {
		if v != nil {
			*field = *v
		}
	}
	set(&d.Step, p.Step)
	set(&d.Error, p.Error)
	set(&d.ProposedName, p.ProposedName)
	if p.Status != nil {
		d.Status = *p.Status
		d.FinishedAt = sql.NullTime{Time: now, Valid: true}
	}
	d, err := q.SaveProgress(ctx, SaveProgressParams{Step: d.Step, Error: d.Error, ProposedName: d.ProposedName, Status: d.Status,
		FinishedAt: d.FinishedAt, HeartbeatAt: now, UpdatedAt: now, ID: d.ID})
	if err != nil {
		return Reported{}, err
	}
	out := Reported{Deploy: d}
	if p.Status != nil {
		if out.CleanUp, err = SettleCopy(ctx, New(tx), d, now); err != nil {
			return Reported{}, err
		}
	}
	if (p.Step != nil && *p.Step == Switched) || (p.Status != nil && *p.Status == "go") {
		if err := q.MarkSwitched(ctx, MarkSwitchedParams{SwitchedAt: sql.NullTime{Time: now, Valid: true}, ID: d.ID}); err != nil {
			return Reported{}, err
		}
		if d.Restore() {
			moved, err := q.MoveGenerationForward(ctx, MoveGenerationForwardParams{ID: d.ProjectID, Generation: d.Generation, Now: now})
			if err != nil {
				return Reported{}, err
			}
			if moved == 1 {
				out.Adopted, _ = Adopt(ctx, tx, d, now)
			}
		}
	}
	if p.Log != nil && *p.Log != "" {
		size, err := q.LogSize(ctx, d.ID)
		if err != nil {
			return Reported{}, err
		}
		if size < LogCap {
			piece := *p.Log
			if room := LogCap - int(size); len(piece) > room {
				piece = strings.ToValidUTF8(piece[:room], "") + truncated
			}
			if err := q.AppendLog(ctx, AppendLogParams{Log: piece, ID: d.ID}); err != nil {
				return Reported{}, err
			}
			out.Appended = piece
		}
	}
	return out, nil
}
