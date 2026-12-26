package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/domains"
)

func boolField(b Body, name string) (val, present, ok bool) {
	raw, present := b[name]
	if !present {
		return false, false, true
	}
	switch strings.TrimSpace(string(raw)) {
	case "true":
		return true, true, true
	case "false":
		return false, true, true
	default:
		return false, true, false
	}
}

func domainError(w http.ResponseWriter, err error) error {
	var (
		notFound domains.NotFound
		busy     domains.Busy
		refused  models.Refused
		failed   domains.Failed
	)
	switch {
	case errors.As(err, &notFound):
		return web.Status(http.StatusNotFound, notFound)
	case errors.As(err, &busy):
		return web.Status(http.StatusConflict, busy)
	case errors.As(err, &refused):
		return web.Status(http.StatusUnprocessableEntity, refused)
	case errors.As(err, &failed):
		return badGatewayAnswer(w, failed.Msg)
	default:
		return err
	}
}

func (c V1) domainSummary(w http.ResponseWriter, r *http.Request, p models.Project) error {
	ctx := r.Context()
	inst, err := models.New(c.DB.Read).CurrentInstallation(ctx)
	if err != nil {
		return err
	}
	summary, err := c.Controller.Domains().Summary(ctx, inst, p)
	if err != nil {
		return err
	}
	return web.JSON(w, http.StatusOK, summary)
}

func (c V1) Domains(w http.ResponseWriter, r *http.Request) error {
	p, err := c.project(r)
	if err != nil {
		return err
	}
	return c.domainSummary(w, r, p)
}

func (c V1) AddDomain(w http.ResponseWriter, r *http.Request) error {
	body, err := readBody(r, v1Body)
	if err != nil {
		return err
	}
	p, err := c.project(r)
	if err != nil {
		return err
	}
	domain, ok := field(body, "domain")
	if !ok {
		return web.Status(http.StatusUnprocessableEntity, errors.New(`send {"domain": "example.com"}`))
	}
	updated, err := c.Controller.Domains().AddDomain(r.Context(), p.ID, domain)
	if err != nil {
		return domainError(w, err)
	}
	return c.domainSummary(w, r, updated)
}

func (c V1) RemoveDomain(w http.ResponseWriter, r *http.Request) error {
	p, err := c.project(r)
	if err != nil {
		return err
	}
	updated, err := c.Controller.Domains().RemoveDomain(r.Context(), p.ID, r.PathValue("domain"))
	if err != nil {
		return domainError(w, err)
	}
	return c.domainSummary(w, r, updated)
}

func (c V1) UpdateDomains(w http.ResponseWriter, r *http.Request) error {
	body, err := readBody(r, v1Body)
	if err != nil && r.ContentLength != 0 {
		return err
	}
	p, err := c.project(r)
	if err != nil {
		return err
	}
	defaultVal, hasDefault, defaultOK := boolField(body, "default_subdomain")
	autoVal, hasAuto, autoOK := boolField(body, "cloudflare_auto_config")
	if !hasDefault && !hasAuto {
		return web.Status(http.StatusUnprocessableEntity, errors.New("send default_subdomain and/or cloudflare_auto_config"))
	}
	if !defaultOK {
		return web.Status(http.StatusUnprocessableEntity, errors.New("default_subdomain must be a boolean"))
	}
	if !autoOK {
		return web.Status(http.StatusUnprocessableEntity, errors.New("cloudflare_auto_config must be a boolean"))
	}

	var defaultPtr, autoPtr *bool
	if hasDefault {
		defaultPtr = &defaultVal
	}
	if hasAuto {
		autoPtr = &autoVal
	}
	updated, err := c.Controller.Domains().UpdateSettings(r.Context(), p.ID, defaultPtr, autoPtr)
	if err != nil {
		return domainError(w, err)
	}
	return c.domainSummary(w, r, updated)
}
