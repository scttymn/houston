package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/dns"
)

func (c Controller) dns(inst models.Installation) dns.DNS {
	return dns.DNS{Installation: inst, API: c.Cloudflare}
}

// pointDNS points <name>.<base> at the tunnel when DNS is host by host, and
// is the DNS mode. A project that has never served keeps its names where
// they are (another host may still answer them: equip's first deploy,
// NO-GO, left its name at 502 while the old copy ran): its first GO points
// them. Cloudflare saying no is a 502.
func (c Controller) pointDNS(ctx context.Context, inst models.Installation, p models.Project) (string, error) {
	if !p.HasDefaultSubdomain() {
		return "disabled", nil
	}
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

// badGateway is Cloudflare's no, answered 502 with its words (gantry keeps
// a 5xx's own words to the log; these are for the person deploying).
type badGateway string

func (e badGateway) Error() string { return string(e) }

// answerBadGateway answers err when it's a badGateway, and reports whether
// it did.
func answerBadGateway(w http.ResponseWriter, err error) (bool, error) {
	var bg badGateway
	if !errors.As(err, &bg) {
		return false, nil
	}
	return true, web.JSON(w, http.StatusBadGateway, map[string]string{"error": string(bg)})
}

func (c Controller) pointDomains(ctx context.Context, inst models.Installation, p models.Project, now time.Time) (map[string]models.DomainState, error) {
	served, err := models.New(c.DB.Read).ProjectHasServed(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	d := c.dns(inst)
	if served {
		c.removeRetiredDomains(ctx, inst, p, now)
	}
	out := map[string]models.DomainState{}
	for _, domain := range p.Domains.V {
		if inst.BaseDomain != "" && domain == p.Host(inst.BaseDomain) {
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

func (c Controller) removeRetiredDomains(ctx context.Context, inst models.Installation, p models.Project, now time.Time) {
	if !inst.CloudflareConnectedAt.Valid || inst.TunnelID == "" {
		return
	}
	removing := p.RemovingDomainNames(inst.BaseDomain)
	if len(removing) == 0 {
		return
	}
	d := c.dns(inst)
	var removed []string
	for _, domain := range removing {
		if err := d.RemoveDomain(ctx, p, domain); err != nil {
			c.Log.Warn("a dropped domain's record wasn't removed", "project", p.Name, "domain", domain, "err", err)
			continue
		}
		removed = append(removed, domain)
	}
	if len(removed) == 0 {
		return
	}
	err := c.DB.Tx(ctx, func(tx *db.Tx) error {
		q := models.New(tx)
		current, err := q.ProjectByID(ctx, p.ID)
		if err != nil {
			return err
		}
		next := map[string]models.RetiringDomainState{}
		for dom, state := range current.RetiringDomains.V {
			next[dom] = state
		}
		changed := false
		for _, dom := range removed {
			if next[dom] == models.DomainRemoving {
				delete(next, dom)
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return q.SetRetiringDomains(ctx, models.SetRetiringDomainsParams{
			RetiringDomains: models.RetiringDomains{V: next},
			UpdatedAt:       now,
			ID:              p.ID,
		})
	})
	if err != nil {
		c.Log.Warn("removed domains weren't cleared from project state", "project", p.Name, "err", err)
	}
}

func hasPointedDomain(p models.Project, base string) bool {
	defaultHost := p.Host(base)
	for _, domain := range p.Domains.V {
		if base != "" && domain == defaultHost {
			continue
		}
		if state := p.DomainStates.V[domain].State; state == "DNS OK" || state == "WILDCARD" {
			return true
		}
	}
	return false
}

func (c Controller) removeDisabledDefaultHost(ctx context.Context, inst models.Installation, p models.Project) {
	if p.DefaultSubdomainLive() || inst.DnsMode != "per_host" || inst.BaseDomain == "" || !inst.CloudflareConnectedAt.Valid || inst.TunnelID == "" {
		return
	}
	host := p.Host(inst.BaseDomain)
	if !hasPointedDomain(p, inst.BaseDomain) {
		c.Log.Warn("default subdomain is off while no custom domain is pointed in Cloudflare", "project", p.Name, "host", host)
	}
	if err := c.dns(inst).RemoveDomain(ctx, p, host); err != nil {
		c.Log.Warn("disabled default subdomain record wasn't removed", "project", p.Name, "host", host, "err", err)
	}
}

// pushMaintenanceRoutes keeps every hostname of a project in maintenance
// on the page, custom domains a sync added or dropped included. Best
// effort: the deploy goes on, and the admin's next toggle pushes again.
func (c Controller) pushMaintenanceRoutes(ctx context.Context, inst models.Installation, p models.Project) {
	if !p.MaintenanceSince.Valid || !inst.CloudflareConnectedAt.Valid || inst.TunnelID == "" {
		return
	}
	if err := c.dns(inst).PushRoutes(ctx, models.New(c.DB.Read), c.Services); err != nil {
		c.Log.Warn("maintenance routes weren't updated", "project", p.Name, "err", err)
	}
}

func (c Controller) pointBestEffort(ctx context.Context, inst models.Installation, p models.Project, canRemoveDefault bool, now time.Time) {
	_, err := c.pointDNS(ctx, inst, p)
	if err == nil {
		var domains map[string]models.DomainState
		if domains, err = c.pointDomains(ctx, inst, p, now); err == nil {
			p.DomainStates = models.DomainStates{V: domains}
		}
	}
	if err != nil {
		c.Log.Warn("DNS wasn't pointed; the next deploy points it", "project", p.Name, "err", err)
	}
	if inst.CloudflareConnectedAt.Valid && inst.TunnelID != "" {
		d := c.dns(inst)
		for _, domain := range p.RetiringDomainNames(inst.BaseDomain) {
			if st := d.PointDomain(ctx, p, domain); st.State != "DNS OK" && st.State != "WILDCARD" {
				c.Log.Warn("retiring custom domain wasn't pointed", "project", p.Name, "domain", domain, "state", st.State, "reason", st.Reason)
			}
		}
	}
	if canRemoveDefault {
		if current, err := models.New(c.DB.Read).ProjectByID(ctx, p.ID); err == nil {
			p.DefaultSubdomain = current.DefaultSubdomain
		}
		c.removeDisabledDefaultHost(ctx, inst, p)
	}
	c.pushMaintenanceRoutes(ctx, inst, p)
}
