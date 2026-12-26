package handover

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
)

var lock sync.Mutex

func Locked(fn func() error) error {
	lock.Lock()
	defer lock.Unlock()
	return fn()
}

func Cancel(ctx context.Context, d *db.DB, id int64, by string, now time.Time) (cleanUp int64, err error) {
	err = Locked(func() error {
		return d.Tx(ctx, func(tx *db.Tx) error {
			cp, err := models.New(tx).CopyByID(ctx, id)
			if err != nil {
				return err
			}
			cleanUp, err = models.CancelCopy(ctx, tx, cp, by, now)
			return err
		})
	})
	return cleanUp, err
}

func (h Handover) Undo(ctx context.Context, cp models.ProjectCopy, confirm, by string, now time.Time) (models.ProjectDeletion, error) {
	refuse := func(format string, args ...any) (models.ProjectDeletion, error) {
		return models.ProjectDeletion{}, models.Refused{Msg: fmt.Sprintf(format, args...)}
	}
	if confirm != cp.ToName {
		return refuse("type %s to confirm", cp.ToName)
	}
	var deletion models.ProjectDeletion
	err := Locked(func() error {
		q := models.New(h.DB.Read)
		freshCopy, err := q.CopyByID(ctx, cp.ID)
		if err != nil {
			return err
		}
		cp = freshCopy
		switch {
		case cp.UndoneAt.Valid:
			return models.Refused{Msg: fmt.Sprintf("the copy to %s was already undone", cp.ToName)}
		case cp.Status != "go" && !(cp.Status == "no_go" && cp.HandedOverAt.Valid):
			return models.Refused{Msg: fmt.Sprintf("the copy to %s isn't done", cp.ToName)}
		case !cp.FromProjectID.Valid:
			return models.Refused{Msg: fmt.Sprintf("%s is deleted: there's nothing to go back to", cp.FromName)}
		case !cp.ProjectID.Valid:
			return models.Refused{Msg: fmt.Sprintf("%s is gone already", cp.ToName)}
		}
		p, err := q.ProjectByID(ctx, cp.ProjectID.Int64)
		if errors.Is(err, sql.ErrNoRows) {
			return models.Refused{Msg: fmt.Sprintf("%s is gone already", cp.ToName)}
		}
		if err != nil {
			return err
		}
		if err := models.CanRequestDeletion(ctx, q, p, now); err != nil {
			return err
		}
		if len(cp.HandedOver.V) > 0 {
			if err := h.back(ctx, cp, false); err != nil {
				var failed Failed
				if errors.As(err, &failed) {
					return models.Refused{Msg: fmt.Sprintf("the hosts didn't go back to %s: %s", cp.FromName, failed)}
				}
				return err
			}
		}
		txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = h.DB.Tx(txCtx, func(tx *db.Tx) (err error) {
			if deletion, err = models.RequestDeletion(txCtx, tx, p, p.Name, false, by, now); err != nil {
				return err
			}
			tq := models.New(tx)
			if err := tq.SetHandedOver(txCtx, models.SetHandedOverParams{
				HandedOver:             models.Names{V: []string{}},
				ForcedDefaultSubdomain: false,
				UpdatedAt:              now,
				ID:                     cp.ID,
			}); err != nil {
				return err
			}
			return tq.MarkUndone(txCtx, models.MarkUndoneParams{Now: sql.NullTime{Time: now, Valid: true}, ID: cp.ID})
		})
		var refused models.Refused
		if errors.As(err, &refused) {
			return models.Refused{Msg: fmt.Sprintf("the hosts are %s's again, but %s wasn't deleted: %s", cp.FromName, cp.ToName, refused.Msg)}
		}
		return err
	})
	return deletion, err
}
