package projects

import (
	"errors"
	"net/http"
	"strings"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/domains"
)

func (c Controller) domainAlert(w http.ResponseWriter, r *http.Request, p models.Project, err error) error {
	var (
		refused  models.Refused
		notFound domains.NotFound
		busy     domains.Busy
		failed   domains.Failed
	)
	switch {
	case errors.As(err, &refused):
		return c.back(w, r, p, "alert", refused.Msg, "#domains")
	case errors.As(err, &notFound):
		return c.back(w, r, p, "alert", notFound.Msg, "#domains")
	case errors.As(err, &busy):
		return c.back(w, r, p, "alert", busy.Msg, "#domains")
	case errors.As(err, &failed):
		return c.back(w, r, p, "alert", failed.Msg, "#domains")
	default:
		return err
	}
}

func (c Controller) AddDomain(w http.ResponseWriter, r *http.Request) error {
	p, err := c.project(r)
	if err != nil {
		return err
	}
	raw := r.PostFormValue("domain")
	if _, err := c.domains().AddDomain(r.Context(), p.ID, raw); err != nil {
		return c.domainAlert(w, r, p, err)
	}
	d, _ := models.NormalizeDomain(raw)
	return c.back(w, r, p, "notice", d+" added.", "#domains")
}

func (c Controller) RemoveDomain(w http.ResponseWriter, r *http.Request) error {
	p, err := c.project(r)
	if err != nil {
		return err
	}
	domain := r.PathValue("domain")
	if _, err := c.domains().RemoveDomain(r.Context(), p.ID, domain); err != nil {
		return c.domainAlert(w, r, p, err)
	}
	return c.back(w, r, p, "notice", strings.TrimSpace(strings.ToLower(domain))+" removed.", "#domains")
}

func (c Controller) SetDefaultSubdomain(w http.ResponseWriter, r *http.Request) error {
	p, err := c.project(r)
	if err != nil {
		return err
	}
	enabled := r.PostFormValue("enabled") == "1"
	if _, err := c.domains().SetDefaultSubdomain(r.Context(), p.ID, enabled); err != nil {
		return c.domainAlert(w, r, p, err)
	}
	if enabled {
		return c.back(w, r, p, "notice", "Default subdomain turned on.", "#domains")
	}
	return c.back(w, r, p, "notice", "Default subdomain turned off.", "#domains")
}

func (c Controller) SetCloudflareAutoConfig(w http.ResponseWriter, r *http.Request) error {
	p, err := c.project(r)
	if err != nil {
		return err
	}
	enabled := r.PostFormValue("enabled") == "1"
	if _, err := c.domains().SetCloudflareAutoConfig(r.Context(), p.ID, enabled); err != nil {
		return c.domainAlert(w, r, p, err)
	}
	if enabled {
		return c.back(w, r, p, "notice", "Cloudflare auto-config turned on.", "#domains")
	}
	return c.back(w, r, p, "notice", "Cloudflare auto-config turned off. Existing DNS records were left untouched.", "#domains")
}
