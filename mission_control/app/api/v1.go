package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
)

var tokenKey = web.NewKey[models.ApiToken]("api_token")

type V1Door struct{ DB *db.DB }

func (d V1Door) Pipeline() web.Pipeline {
	return web.Pipeline{web.AcceptJSON, d.authenticate, Door{DB: d.DB}.requireSetup}
}

func (d V1Door) authenticate(w http.ResponseWriter, r *http.Request) error {
	given, _ := web.BearerToken(r)
	refused := web.Status(http.StatusUnauthorized, errors.New("the API token is missing, wrong or revoked"))
	if !strings.HasPrefix(given, "hou_") {
		return refused
	}
	token, err := models.New(d.DB.Read).APITokenByDigest(r.Context(), models.Digest(given))
	if err != nil {
		return refused
	}
	now := time.Now()
	if err := models.New(d.DB.Write).MarkTokenUsed(r.Context(), models.MarkTokenUsedParams{Now: sqlTime(now), ID: token.ID,
		Before: sqlTime(now.Add(-time.Minute))}); err != nil {
		return err
	}
	web.Set(r, tokenKey, token)
	return nil
}

type V1 struct {
	Controller
	Version string
}

func (c V1) Me(w http.ResponseWriter, r *http.Request) error {
	token, _ := web.Get(r, tokenKey)
	inst, err := models.New(c.DB.Read).CurrentInstallation(r.Context())
	if err != nil {
		return err
	}
	var latest, updating *string
	if newer := models.NewerRelease(c.Version, inst.LatestRelease); newer != "" {
		latest = &newer
	}
	if running, err := models.New(c.DB.Read).RunningUpdate(r.Context()); err == nil {
		updating = &running.ToVersion
	}
	return web.JSON(w, http.StatusOK, map[string]any{"token": token.Name, "server": inst.BaseDomain, "version": c.Version,
		"latest": latest, "updating": updating})
}
