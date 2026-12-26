package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
)

const (
	syncBody                  = 4 << 20
	composeDomainsWarningText = "x-houston.domains and x-houston.default_subdomain in compose.yml are ignored after initial setup; manage domains in Mission Control or with houston domains"
)

type syncAnswer struct {
	Project    string                        `json:"project"`
	Host       string                        `json:"host"`
	Hosts      []string                      `json:"hosts"`
	DNS        string                        `json:"dns"`
	Domains    map[string]models.DomainState `json:"domains"`
	Generation int64                         `json:"generation"`
	Warnings   []string                      `json:"warnings,omitempty"`
}

func syncDNSMode(inst models.Installation, p models.Project, served bool) string {
	if !p.CloudflareAutoConfig {
		return "manual"
	}
	if inst.DnsMode != "per_host" {
		return "wildcard"
	}
	if !served {
		return "after_first_go"
	}
	return "per_host"
}

func (c Controller) Sync(w http.ResponseWriter, r *http.Request) error {
	body, err := readBody(r, syncBody)
	if err != nil {
		return err
	}
	s, errs := models.ParseSync(body)
	if errs != nil {
		return web.JSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "compose.yml doesn't match what Houston expects", "errors": errs})
	}
	ctx, now := r.Context(), time.Now()
	token := r.Header.Get("X-Houston-Deploy-Token")
	if s.RestoreDeploy != nil {
		return c.check(w, r, s, body, token)
	}
	q := models.New(c.DB.Read)
	if s.ClaimedDeploy != nil {
		if err := c.claimMatches(ctx, q, s, token); err != nil {
			return err
		}
	}
	existing, err := q.ProjectByName(ctx, s.Name)
	switch {
	case err == nil:
		if deleting, err := models.Deleting(ctx, q, existing.ID); err != nil {
			return err
		} else if deleting {
			return web.Status(http.StatusConflict, fmt.Errorf("%s is being deleted", existing.Name))
		}
		restoring, err := q.RestoreHolding(ctx, models.RestoreHoldingParams{ProjectID: existing.ID, Since: now.Add(-models.StaleAfter)})
		if err == nil {
			return web.Status(http.StatusConflict, fmt.Errorf("restore #%d is %s; wait for it", restoring.Number, restoring.StatusWords()))
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, adoptErr, err := models.CatchUp(ctx, c.DB, existing, s.ServingGeneration, s.ServingSHA, now); err != nil {
			return err
		} else if adoptErr != nil {
			c.Log.Warn("a restore's compose.yml wasn't applied as its project caught up", "project", s.Name, "err", adoptErr)
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}

	inst, err := q.CurrentInstallation(ctx)
	if err != nil {
		return err
	}
	var saved models.SaveResult
	err = c.DB.Tx(ctx, func(tx *db.Tx) error {
		if s.ClaimedDeploy != nil {
			if err := c.claimMatches(ctx, models.New(tx), s, token); err != nil {
				return err
			}
		}
		var saveErr error
		saved, saveErr = s.Save(ctx, tx, inst.BaseDomain, now)
		return saveErr
	})
	var refused models.Refused
	if errors.As(err, &refused) {
		return web.Status(http.StatusUnprocessableEntity, refused)
	}
	if err != nil {
		return err
	}
	project := saved.Project
	c.Live.Refresh(FlightBoard, "")
	if missing, err := c.missingSecrets(ctx, project.ID, s.Variables); err != nil || len(missing) > 0 {
		return hold(w, missing, err)
	}
	if err := c.placement().Place(ctx, project, project.DataGeneration, project.Volumes.V); errors.As(err, &refused) {
		return web.Status(http.StatusUnprocessableEntity, refused)
	} else if err != nil {
		return err
	}
	served, err := q.ProjectHasServed(ctx, project.ID)
	if err != nil {
		return err
	}
	var warnings []string
	if saved.IgnoredComposeDomains {
		warnings = append(warnings, composeDomainsWarningText)
	}
	return web.JSON(w, http.StatusOK, syncAnswer{
		Project:    project.Name,
		Host:       project.PrimaryHost(inst.BaseDomain),
		Hosts:      project.Hostnames(inst.BaseDomain),
		DNS:        syncDNSMode(inst, project, served),
		Domains:    states(project.DomainStates.V),
		Generation: project.DataGeneration,
		Warnings:   warnings,
	})
}

func (c Controller) claimMatches(ctx context.Context, q *models.Queries, s models.Sync, token string) error {
	claimed, err := q.DeployByID(ctx, *s.ClaimedDeploy)
	if errors.Is(err, sql.ErrNoRows) {
		return web.Status(http.StatusUnprocessableEntity, errors.New("no such deploy"))
	}
	if err != nil {
		return err
	}
	if !claimed.OwnedBy(token) {
		return web.Status(http.StatusForbidden, errors.New("that token isn't this deploy's"))
	}
	if !claimed.InFlight() {
		why := claimed.Error
		if why == "" {
			why = claimed.Status
		}
		return web.Status(http.StatusConflict, fmt.Errorf("deploy #%d is no longer in flight (%s); it was finished or taken over", claimed.Number, why))
	}
	project, err := q.ProjectByID(ctx, claimed.ProjectID)
	if err != nil {
		return err
	}
	if project.Name != s.Name {
		return web.Status(http.StatusUnprocessableEntity, fmt.Errorf("compose.yml names project %q, but deploy #%d is for %s; nothing was synced", s.Name, claimed.Number, project.Name))
	}
	return nil
}

func (c Controller) check(w http.ResponseWriter, r *http.Request, s models.Sync, body Body, token string) error {
	ctx, now := r.Context(), time.Now()
	q := models.New(c.DB.Read)
	restore, err := q.DeployByID(ctx, *s.RestoreDeploy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var project models.Project
	if err == nil {
		if project, err = q.ProjectByID(ctx, restore.ProjectID); err != nil {
			return err
		}
	}
	if !restore.Restore() || project.Name != s.Name {
		return web.Status(http.StatusUnprocessableEntity, errors.New("no such restore"))
	}
	if !restore.OwnedBy(token) {
		return web.Status(http.StatusForbidden, errors.New("that token isn't this restore's"))
	}
	inst, err := q.CurrentInstallation(ctx)
	if err != nil {
		return err
	}
	if _, adoptErr, err := models.CatchUp(ctx, c.DB, project, s.ServingGeneration, s.ServingSHA, now); err != nil {
		return err
	} else if adoptErr != nil {
		c.Log.Warn("a restore's compose.yml wasn't applied as its project caught up", "project", s.Name, "err", adoptErr)
	}
	for _, k := range []string{"restore_deploy", "serving_generation", "serving_sha"} {
		delete(body, k)
	}
	kept, err := json.Marshal(body)
	if err != nil {
		return err
	}
	n, err := models.New(c.DB.Write).KeepRestoreSync(ctx, models.KeepRestoreSyncParams{SyncPayload: sql.NullString{String: string(kept), Valid: true}, ID: restore.ID})
	if err != nil {
		return err
	}
	if n != 1 {
		return web.Status(http.StatusConflict, fmt.Errorf("restore #%d is no longer in flight", restore.Number))
	}
	if missing, err := c.missingSecrets(ctx, project.ID, s.Variables); err != nil || len(missing) > 0 {
		return hold(w, missing, err)
	}
	if project, err = q.ProjectByID(ctx, project.ID); err != nil {
		return err
	}
	served, err := q.ProjectHasServed(ctx, project.ID)
	if err != nil {
		return err
	}
	return web.JSON(w, http.StatusOK, syncAnswer{
		Project:    project.Name,
		Host:       project.PrimaryHost(inst.BaseDomain),
		Hosts:      project.Hostnames(inst.BaseDomain),
		DNS:        syncDNSMode(inst, project, served),
		Domains:    states(project.DomainStates.V),
		Generation: project.DataGeneration,
	})
}

func (c Controller) missingSecrets(ctx context.Context, projectID int64, vars []models.Variable) ([]string, error) {
	values, err := models.Secrets(ctx, models.New(c.DB.Read), projectID)
	if err != nil {
		return nil, err
	}
	return models.MissingSecrets(vars, values), nil
}

func hold(w http.ResponseWriter, missing []string, err error) error {
	if err != nil {
		return err
	}
	return web.JSON(w, http.StatusUnprocessableEntity, map[string]any{
		"error": fmt.Sprintf("HOLD: set %s in Mission Control first", web.Sentence(missing)), "missing": missing})
}

func states(s map[string]models.DomainState) map[string]models.DomainState {
	if s == nil {
		return map[string]models.DomainState{}
	}
	return s
}
