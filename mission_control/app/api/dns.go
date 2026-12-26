package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/dns"
)

func (c Controller) dns(inst models.Installation) dns.DNS {
	return dns.DNS{Installation: inst, API: c.Cloudflare}
}

func (c Controller) pointDNS(ctx context.Context, inst models.Installation, p models.Project) (string, error) {
	if inst.DnsMode != "per_host" {
		return "wildcard", nil
	}
	served, err := models.New(c.DB.Read).ProjectHasServed(ctx, p.ID)
	if err != nil {
		return "", err
	}
	if !served {
		return "after_first_go", nil
	}
	err = c.dns(inst).PointHost(ctx, p)
	var cf *cloudflare.Error
	if errors.As(err, &cf) {
		return "", badGateway(fmt.Sprintf("Cloudflare said no while pointing %s at the tunnel: %s", p.Host(inst.BaseDomain), cf.Msg))
	}
	return "per_host", err
}

type badGateway string

func (e badGateway) Error() string { return string(e) }

func answerBadGateway(w http.ResponseWriter, err error) (bool, error) {
	var bg badGateway
	if !errors.As(err, &bg) {
		return false, nil
	}
	return true, web.JSON(w, http.StatusBadGateway, map[string]string{"error": string(bg)})
}

func (c Controller) pointDomains(ctx context.Context, inst models.Installation, p models.Project, dropped []string, now time.Time) (map[string]models.DomainState, error) {
	served, err := models.New(c.DB.Read).ProjectHasServed(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	d := c.dns(inst)
	if served {
		for _, domain := range dropped {
			if err := d.RemoveDomain(ctx, p, domain); err != nil {
				c.Log.Warn("a dropped domain's record wasn't removed", "domain", domain, "err", err)
			}
		}
	}
	out := map[string]models.DomainState{}
	for _, domain := range p.Domains.V {
		if domain == p.Host(inst.BaseDomain) {
			continue
		}
		if served {
			out[domain] = d.PointDomain(ctx, p, domain)
		} else {
			out[domain] = models.DomainState{State: "AFTER FIRST GO", Reason: "pointed here once a deploy of " + p.Name + " is GO"}
		}
	}
	err = models.New(c.DB.Write).SetDomainStates(ctx, models.SetDomainStatesParams{DomainStates: models.DomainStates{V: out}, UpdatedAt: now, ID: p.ID})
	return out, err
}

func (c Controller) pushMaintenanceRoutes(ctx context.Context, inst models.Installation, p models.Project) {
	if !p.MaintenanceSince.Valid {
		return
	}
	if err := c.dns(inst).PushRoutes(ctx, models.New(c.DB.Read), c.Services); err != nil {
		c.Log.Warn("maintenance routes weren't updated", "project", p.Name, "err", err)
	}
}

func (c Controller) pointBestEffort(ctx context.Context, inst models.Installation, a *models.Adopted, now time.Time) {
	if a == nil {
		return
	}
	_, err := c.pointDNS(ctx, inst, a.Project)
	if err == nil {
		_, err = c.pointDomains(ctx, inst, a.Project, a.Dropped, now)
	}
	if err != nil {
		c.Log.Warn("DNS for a restored compose.yml wasn't pointed; the next deploy points it", "project", a.Project.Name, "err", err)
	}
}
