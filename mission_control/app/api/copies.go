package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/internal/mission"
	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/gitremote"
	"github.com/scttymn/houston/mission_control/app/services/handover"
)

type copyView struct {
	ID           int64      `json:"id"`
	From         string     `json:"from"`
	To           string     `json:"to"`
	Status       string     `json:"status"`
	Deploy       *int64     `json:"deploy"`
	Sha          string     `json:"sha"`
	By           string     `json:"by"`
	Error        *string    `json:"error"`
	HandedOver   []string   `json:"handed_over"`
	HandedOverAt *time.Time `json:"handed_over_at"`
	UndoneAt     *time.Time `json:"undone_at"`
}

func (c Controller) viewCopy(ctx context.Context, cp models.ProjectCopy) copyView {
	v := copyView{ID: cp.ID, From: cp.FromName, To: cp.ToName, Status: cp.Status, Sha: cp.Sha, By: cp.RequestedBy, Error: orNull(cp.Error),
		HandedOver: cp.HandedOver.V, HandedOverAt: timeOrNull(cp.HandedOverAt), UndoneAt: timeOrNull(cp.UndoneAt)}
	if v.HandedOver == nil {
		v.HandedOver = []string{}
	}
	if cp.DeployID.Valid {
		if d, err := models.New(c.DB.Read).DeployByID(ctx, cp.DeployID.Int64); err == nil {
			v.Deploy = &d.Number
		}
	}
	return v
}

func (c Controller) ownCopy(r *http.Request) (models.Deploy, models.ProjectCopy, error) {
	var cp models.ProjectCopy
	d, err := c.ownDeploy(r, "copy", func(d models.Deploy) error {
		var err error
		if d.Kind == "copy" {
			cp, err = models.New(c.DB.Read).CopyByDeploy(r.Context(), sqlNumber(d.ID))
		}
		if d.Kind != "copy" || err != nil {
			return web.Status(http.StatusUnprocessableEntity, fmt.Errorf("deploy #%d isn't a copy", d.Number))
		}
		return nil
	})
	return d, cp, err
}

func (c Controller) dataView(data models.CopyData, now time.Time) any {
	if data.Run == nil {
		return map[string]any{"id": 0, "status": data.Status, "error": orNull(data.Error)}
	}
	v := viewBackup(*data.Run, now)
	if data.Error != "" {
		v.Error = &data.Error
	}
	return v
}

func (c Controller) CreateCopyData(w http.ResponseWriter, r *http.Request) error {
	d, _, err := c.ownCopy(r)
	if err != nil {
		return err
	}
	ctx, now := r.Context(), time.Now()
	var data models.CopyData
	err = c.DB.Tx(ctx, func(tx *db.Tx) (err error) {
		data, err = models.StartCopyData(ctx, tx, c.Snapshot, d, now)
		return err
	})
	if err != nil {
		return err
	}
	return web.JSON(w, http.StatusAccepted, c.dataView(data, now))
}

func (c Controller) ShowCopyData(w http.ResponseWriter, r *http.Request) error {
	d, _, err := c.ownCopy(r)
	if err != nil {
		return err
	}
	ctx, now := r.Context(), time.Now()
	var data models.CopyData
	err = c.DB.Tx(ctx, func(tx *db.Tx) (err error) {
		data, err = models.CopyDataStatus(ctx, tx, c.Snapshot, d, now)
		return err
	})
	if err != nil {
		return err
	}
	return web.JSON(w, http.StatusOK, c.dataView(data, now))
}

func (c Controller) handover(inst models.Installation) handover.Handover {
	return handover.Handover{DB: c.DB, Docker: c.DockerCLI, Installation: inst, Cloudflare: c.Cloudflare, Services: c.Services, Log: c.Log}
}

func (c Controller) Handover(w http.ResponseWriter, r *http.Request) error {
	d, cp, err := c.ownCopy(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	q := models.New(c.DB.Read)
	inst, err := q.CurrentInstallation(ctx)
	if err != nil {
		return err
	}
	to, err := q.ProjectByID(ctx, d.ProjectID)
	if err != nil {
		return err
	}
	var moved []string
	err = handover.Locked(func() error {
		if d, err := models.New(c.DB.Read).DeployByID(ctx, d.ID); err != nil || !d.InFlight() {
			if err != nil {
				return err
			}
			return web.Status(http.StatusConflict, fmt.Errorf("copy #%d was cancelled", d.Number))
		}
		if cp, err = models.New(c.DB.Read).CopyByDeploy(ctx, sqlNumber(d.ID)); err != nil {
			return err
		}
		moved, err = c.handover(inst).Forward(ctx, cp, to)
		return err
	})
	var failed handover.Failed
	if errors.As(err, &failed) {
		return web.Status(http.StatusUnprocessableEntity, failed)
	}
	if err != nil {
		return err
	}
	c.enqueueInitDNS(ctx, []int64{to.ID})
	return web.JSON(w, http.StatusOK, map[string][]string{"handed_over": moved})
}

func (c Controller) ShowHandover(w http.ResponseWriter, r *http.Request) error {
	d, cp, err := c.ownCopy(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	err = handover.Locked(func() error {
		var err error
		cp, err = models.New(c.DB.Read).CopyByDeploy(ctx, sqlNumber(d.ID))
		return err
	})
	if err != nil {
		return err
	}
	moved := cp.HandedOver.V
	if moved == nil {
		moved = []string{}
	}
	return web.JSON(w, http.StatusOK, map[string]any{
		"handed_over":    moved,
		"handed_over_at": timeOrNull(cp.HandedOverAt),
	})
}

func (c Controller) readRepo(ctx context.Context, p models.Project) (string, *mission.Inspection, string) {
	return c.Git.Read(ctx, gitremote.Link{RepoURL: p.RepoUrl, Branch: p.Branch, ComposePath: p.ComposePath, DeployKey: p.DeployKeyPrivate.Reveal()})
}

func by(r *http.Request) string {
	token, _ := web.Get(r, tokenKey)
	return "token " + token.Name
}

func (c V1) RequestCopy(w http.ResponseWriter, r *http.Request) error {
	body, err := readBody(r, v1Body)
	if err != nil {
		return err
	}
	from, err := c.project(r)
	if err != nil {
		return err
	}
	confirm, _ := field(body, "confirm")
	ctx := r.Context()
	cp, err := models.RequestCopy(ctx, c.DB, c.readRepo, from, confirm, by(r), time.Now())
	var refused models.Refused
	if errors.As(err, &refused) {
		return web.Status(http.StatusUnprocessableEntity, refused)
	}
	if err != nil {
		return err
	}
	c.Live.Refresh(FlightBoard, "")
	return web.JSON(w, http.StatusAccepted, map[string]any{"copy": c.viewCopy(ctx, cp)})
}

func (c V1) copyOf(r *http.Request) (models.Project, models.ProjectCopy, error) {
	p, err := c.project(r)
	if err != nil {
		return p, models.ProjectCopy{}, err
	}
	cp, err := models.New(c.DB.Read).CopyOf(r.Context(), sqlNumber(p.ID))
	if err != nil {
		return p, cp, web.Status(http.StatusNotFound, errors.New(p.Name+" isn't a copy"))
	}
	return p, cp, nil
}

func (c V1) CancelCopy(w http.ResponseWriter, r *http.Request) error {
	_, cp, err := c.copyOf(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	cleanUp, err := handover.Cancel(ctx, c.DB, cp.ID, by(r), time.Now())
	var refused models.Refused
	if errors.As(err, &refused) {
		return web.Status(http.StatusUnprocessableEntity, refused)
	}
	if err != nil {
		return err
	}
	if cleanUp != 0 {
		if _, err := c.CopyCleanUp.Enqueue(ctx, models.CopyArgs{ID: cleanUp}); err != nil {
			return err
		}
	}
	c.Live.Refresh(FlightBoard, "")
	if cp, err = models.New(c.DB.Read).CopyByID(ctx, cp.ID); err != nil {
		return err
	}
	return web.JSON(w, http.StatusOK, map[string]any{"copy": c.viewCopy(ctx, cp)})
}

func (c V1) UndoCopy(w http.ResponseWriter, r *http.Request) error {
	body, err := readBody(r, v1Body)
	if err != nil {
		return err
	}
	_, cp, err := c.copyOf(r)
	if err != nil {
		return err
	}
	confirm, _ := field(body, "confirm")
	ctx := r.Context()
	inst, err := models.New(c.DB.Read).CurrentInstallation(ctx)
	if err != nil {
		return err
	}
	deletion, err := c.handover(inst).Undo(ctx, cp, confirm, by(r), time.Now())
	var refused models.Refused
	if errors.As(err, &refused) {
		return web.Status(http.StatusUnprocessableEntity, refused)
	}
	if err != nil {
		return err
	}
	bg := context.WithoutCancel(ctx)
	if _, err := c.Delete.Enqueue(bg, models.DeletionArgs{ID: deletion.ID}); err != nil {
		return err
	}
	c.Live.Refresh(FlightBoard, "")
	if cp, err = models.New(c.DB.Read).CopyByID(bg, cp.ID); err != nil {
		return err
	}
	return web.JSON(w, http.StatusAccepted, map[string]any{"deletion": c.viewDeletion(bg, deletion, false), "copy": c.viewCopy(bg, cp)})
}

func (c Controller) cleanUpCopies(ctx context.Context, ids []int64) {
	for _, id := range ids {
		if _, err := c.CopyCleanUp.Enqueue(ctx, models.CopyArgs{ID: id}); err != nil {
			c.Log.Error("a copy's clean-up wasn't queued", "copy", id, "err", err)
		}
	}
}
