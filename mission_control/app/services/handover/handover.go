package handover

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/kamalproxy"
)

const (
	catchAll                 = "houston-handover"
	applyTimeout             = 3 * time.Minute
	rollbackTimeout          = time.Minute
	defaultLeaseWaitTimeout  = 5 * time.Second
	defaultDeployWaitTimeout = 15 * time.Second
	defaultLeaseRetryEvery   = 100 * time.Millisecond
)

type Failed string

func (f Failed) Error() string { return string(f) }

type Handover struct {
	DB                *db.DB
	Docker            dockercmd.Runner
	Installation      models.Installation
	Cloudflare        string
	Services          dns.Services
	Provider          func(models.Installation) dns.Provider
	Log               *slog.Logger
	Now               func() time.Time
	LeaseWaitTimeout  time.Duration
	DeployWaitTimeout time.Duration
	LeaseRetryEvery   time.Duration
}

func (h Handover) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h Handover) leaseWaitTimeout() time.Duration {
	if h.LeaseWaitTimeout > 0 {
		return h.LeaseWaitTimeout
	}
	return defaultLeaseWaitTimeout
}

func (h Handover) deployWaitTimeout() time.Duration {
	if h.DeployWaitTimeout > 0 {
		return h.DeployWaitTimeout
	}
	return defaultDeployWaitTimeout
}

func (h Handover) leaseRetryEvery() time.Duration {
	if h.LeaseRetryEvery > 0 {
		return h.LeaseRetryEvery
	}
	return defaultLeaseRetryEvery
}

func (h Handover) provider() dns.Provider {
	if h.Provider != nil {
		return h.Provider(h.Installation)
	}
	return dns.DNS{Installation: h.Installation, API: h.Cloudflare}
}

func (h Handover) readState(ctx context.Context) (map[string]kamalproxy.Service, error) {
	services, err := (kamalproxy.Proxy{Docker: h.Docker}).ReadState(ctx)
	var failed kamalproxy.Failed
	if errors.As(err, &failed) {
		return nil, Failed(failed)
	}
	return services, err
}

type retryableBusy struct {
	err      error
	isDeploy bool
}

func (e retryableBusy) Error() string { return e.err.Error() }

type deployGuard int

const (
	blockAnyBusyDeploy deployGuard = iota
	blockInFlightDeploy
)

func checkDeployGuard(ctx context.Context, q *models.Queries, p models.Project, guard deployGuard, excludeDeployID sql.NullInt64) error {
	var (
		busy models.Deploy
		err  error
	)
	switch guard {
	case blockAnyBusyDeploy:
		busy, err = q.BusyDeploy(ctx, p.ID)
	case blockInFlightDeploy:
		busy, err = q.DeployInFlight(ctx, p.ID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if excludeDeployID.Valid && busy.ID == excludeDeployID.Int64 {
		return nil
	}
	what := "deploy"
	if busy.Restore() {
		what = "restore"
	}
	return Failed(fmt.Sprintf("%s #%d of %s is %s; wait for #%d", what, busy.Number, p.Name, busy.StatusWords(), busy.Number))
}

func (h Handover) acquireLeases(ctx context.Context, guard deployGuard, excludeDeployID sql.NullInt64, excludeCopyID int64, ids ...sql.NullInt64) ([]models.DomainLease, error) {
	var unique []int64
	for _, id := range ids {
		if id.Valid && !slices.Contains(unique, id.Int64) {
			unique = append(unique, id.Int64)
		}
	}
	slices.Sort(unique)
	var leaseDeadline, deployDeadline time.Time
	retryEvery := h.leaseRetryEvery()
	for {
		var leases []models.DomainLease
		err := h.DB.Tx(ctx, func(tx *db.Tx) error {
			q := models.New(tx)
			if updating, err := q.UpdateRunning(ctx); err != nil {
				return err
			} else if updating {
				return Failed("Houston is updating; wait for the update")
			}
			now := h.now()
			for _, id := range unique {
				p, err := q.ProjectByID(ctx, id)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				if active, err := q.ActiveCopyFrom(ctx, sql.NullInt64{Int64: p.ID, Valid: true}); err == nil && active.ID != excludeCopyID {
					return Failed(fmt.Sprintf("%s is being copied to %s; wait for the copy", p.Name, active.ToName))
				} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if err := checkDeployGuard(ctx, q, p, guard, excludeDeployID); err != nil {
					var failed Failed
					if guard == blockInFlightDeploy && errors.As(err, &failed) {
						return retryableBusy{err: err, isDeploy: true}
					}
					return err
				}
				lease, ok, err := models.AcquireDomainLease(ctx, q, id, now)
				if err != nil {
					return err
				}
				if !ok {
					return retryableBusy{err: Failed("domains are being updated; try again")}
				}
				leases = append(leases, lease)
			}
			return nil
		})
		if err == nil {
			return leases, nil
		}
		var busy retryableBusy
		if !errors.As(err, &busy) {
			return nil, err
		}
		now := h.now()
		var deadline time.Time
		if busy.isDeploy {
			if deployDeadline.IsZero() {
				deployDeadline = now.Add(h.deployWaitTimeout())
			}
			deadline = deployDeadline
		} else {
			if leaseDeadline.IsZero() {
				leaseDeadline = now.Add(h.leaseWaitTimeout())
			}
			deadline = leaseDeadline
		}
		if !now.Before(deadline) {
			return nil, busy.err
		}
		timer := time.NewTimer(retryEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (h Handover) releaseLeases(leases []models.DomainLease) {
	for i := len(leases) - 1; i >= 0; i-- {
		_ = models.ReleaseDomainLease(h.DB, leases[i])
	}
}

func (h Handover) Forward(ctx context.Context, c models.ProjectCopy, to models.Project) ([]string, error) {
	leases, err := h.acquireLeases(ctx, blockInFlightDeploy, c.DeployID, c.ID, c.FromProjectID, c.ProjectID)
	if err != nil {
		return nil, err
	}
	defer h.releaseLeases(leases)

	applyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), applyTimeout)
	defer cancel()

	q := models.New(h.DB.Read)
	if c.ProjectID.Valid {
		if fresh, err := q.ProjectByID(applyCtx, c.ProjectID.Int64); err == nil {
			to = fresh
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	var from models.Project
	fromPresent := false
	if c.FromProjectID.Valid {
		if fresh, err := q.ProjectByID(applyCtx, c.FromProjectID.Int64); err == nil {
			from, fromPresent = fresh, true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	services, err := h.readState(applyCtx)
	if err != nil {
		return nil, err
	}
	taker, ok := services[c.ToName+"-web"]
	if !ok {
		return nil, Failed(c.ToName + "-web isn't in kamal-proxy yet")
	}
	base := h.Installation.BaseDomain
	wanted := to.Hostnames(base)
	var giver *kamalproxy.Service
	proxyShared := []string{}
	if g, ok := services[c.FromName+"-web"]; ok {
		giver = &g
		for _, host := range g.Hosts {
			if slices.Contains(wanted, host) {
				proxyShared = append(proxyShared, host)
			}
		}
	}
	var giverHosts []string
	if giver != nil {
		for _, host := range giver.Hosts {
			if !slices.Contains(proxyShared, host) {
				giverHosts = append(giverHosts, host)
			}
		}
	}
	transferred := slices.Clone(proxyShared)
	if fromPresent {
		for _, host := range from.Hostnames(base) {
			if slices.Contains(wanted, host) && !slices.Contains(transferred, host) {
				transferred = append(transferred, host)
			}
		}
	}
	if fromPresent && len(transferred) > 0 {
		if _, _, _, _, err := planHostRemoval(applyCtx, q, from, base, transferred, true); err != nil {
			return nil, err
		}
	}
	if err := h.move(applyCtx, giver, taker, proxyShared, giverHosts, wanted, c.FromName, c.FromName); err != nil {
		return nil, err
	}
	prov := h.provider()
	rb := h.newRollback()
	rb.restoreProxy = func(rbCtx context.Context) error {
		return h.moveBack(rbCtx, services, c.FromName)
	}
	if to.CloudflareAutoConfig && prov.Configured() && len(transferred) > 0 {
		for _, host := range transferred {
			tr, err := prov.TransferDomain(applyCtx, c.FromName, c.ToName, host)
			rb.recordTransfer(prov, c.FromName, c.ToName, host, tr)
			if err != nil {
				rbErrs := rb.run()
				var cf *cloudflare.Error
				if errors.As(err, &cf) {
					return nil, withRollbackErrors(Failed("Cloudflare said no while moving the hosts' records: "+cf.Msg), rbErrs)
				}
				return nil, withRollbackErrors(err, rbErrs)
			}
		}
	}
	doneAt := h.now()
	beforeFrom := beforeDomainsParams(from)
	beforeCopy := models.SetHandedOverParams{
		HandedOver:             c.HandedOver,
		HandedOverAt:           c.HandedOverAt,
		ForcedDefaultSubdomain: c.ForcedDefaultSubdomain,
		UpdatedAt:              c.UpdatedAt,
		ID:                     c.ID,
	}
	fromMaint := fromPresent && from.MaintenanceSince.Valid
	toMaint := to.MaintenanceSince.Valid
	err = h.DB.Tx(applyCtx, func(tx *db.Tx) error {
		tq := models.New(tx)
		forcedDefault := false
		if fromPresent && len(transferred) > 0 {
			nextDomains, nextDefault, forced, nextStates, err := planHostRemoval(applyCtx, tq, from, base, transferred, true)
			if err != nil {
				return err
			}
			forcedDefault = forced
			updatedFrom, err := tq.SetDomains(applyCtx, models.SetDomainsParams{
				Domains:              models.Names{V: nextDomains},
				DefaultSubdomain:     nextDefault,
				CloudflareAutoConfig: from.CloudflareAutoConfig,
				DomainStates:         models.DomainStates{V: nextStates},
				UpdatedAt:            doneAt,
				ID:                   from.ID,
			})
			if err != nil {
				return err
			}
			fromMaint = fromMaint || updatedFrom.MaintenanceSince.Valid
		}
		if c.ProjectID.Valid && len(transferred) > 0 {
			if freshTo, err := tq.ProjectByID(applyCtx, c.ProjectID.Int64); err == nil {
				toMaint = toMaint || freshTo.MaintenanceSince.Valid
			}
		}
		return tq.SetHandedOver(applyCtx, models.SetHandedOverParams{
			HandedOver:             models.Names{V: transferred},
			HandedOverAt:           sql.NullTime{Time: doneAt, Valid: true},
			ForcedDefaultSubdomain: forcedDefault,
			UpdatedAt:              doneAt,
			ID:                     c.ID,
		})
	})
	if err != nil {
		return nil, withRollbackErrors(err, rb.run())
	}
	if len(transferred) > 0 && (fromMaint || toMaint) && prov.Configured() {
		rb.restoreDB = func(rbCtx context.Context) error {
			return h.DB.Tx(rbCtx, func(tx *db.Tx) error {
				tq := models.New(tx)
				if fromPresent {
					if _, err := tq.SetDomains(rbCtx, beforeFrom); err != nil {
						return err
					}
				}
				return tq.SetHandedOver(rbCtx, beforeCopy)
			})
		}
		rb.restoreRoutes = func(rbCtx context.Context) error {
			return prov.PushRoutes(rbCtx, models.New(h.DB.Read), h.Services)
		}
		if err := prov.PushRoutes(applyCtx, models.New(h.DB.Read), h.Services); err != nil {
			rbErrs := rb.run()
			var cf *cloudflare.Error
			if errors.As(err, &cf) {
				return nil, withRollbackErrors(Failed("Cloudflare said no while updating maintenance routes: "+cf.Msg), rbErrs)
			}
			return nil, withRollbackErrors(err, rbErrs)
		}
	}
	return transferred, nil
}

func (h Handover) Back(ctx context.Context, c models.ProjectCopy) error {
	return h.back(ctx, c, true)
}

func (h Handover) back(ctx context.Context, c models.ProjectCopy, clearHandedOverAt bool) error {
	leases, err := h.acquireLeases(ctx, blockAnyBusyDeploy, sql.NullInt64{}, c.ID, c.FromProjectID, c.ProjectID)
	if err != nil {
		return err
	}
	defer h.releaseLeases(leases)

	applyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), applyTimeout)
	defer cancel()

	q := models.New(h.DB.Read)
	fromAuto, toAuto := true, true
	var from, to models.Project
	var fromPresent, toPresent bool
	if c.FromProjectID.Valid {
		if p, err := q.ProjectByID(applyCtx, c.FromProjectID.Int64); err == nil {
			from, fromPresent = p, true
			fromAuto = p.CloudflareAutoConfig
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if c.ProjectID.Valid {
		if p, err := q.ProjectByID(applyCtx, c.ProjectID.Int64); err == nil {
			to, toPresent = p, true
			toAuto = p.CloudflareAutoConfig
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	base := h.Installation.BaseDomain
	var exclude []int64
	if fromPresent {
		exclude = append(exclude, from.ID)
	}
	if toPresent {
		exclude = append(exclude, to.ID)
	}
	owners, err := models.HostOwnersExcludingPendingCopies(applyCtx, q, base, exclude...)
	if err != nil {
		return err
	}
	returning := make([]string, 0, len(c.HandedOver.V))
	for _, host := range c.HandedOver.V {
		if _, claimedElsewhere := owners[host]; !claimedElsewhere {
			returning = append(returning, host)
		}
	}

	services, err := h.readState(applyCtx)
	if err != nil {
		return err
	}
	giver, ok := services[c.ToName+"-web"]
	if !ok {
		return Failed(c.ToName + "-web isn't in kamal-proxy")
	}
	taker, ok := services[c.FromName+"-web"]
	if !ok {
		return Failed(c.FromName + "-web isn't in kamal-proxy any more: its container is gone")
	}
	var movingFromGiver, giverHosts []string
	for _, host := range giver.Hosts {
		if slices.Contains(returning, host) {
			movingFromGiver = append(movingFromGiver, host)
		} else {
			giverHosts = append(giverHosts, host)
		}
	}
	placeholder := models.Placeholder(c.FromName)
	var takerHosts []string
	for _, host := range taker.Hosts {
		if len(returning) > 0 && host == placeholder {
			continue
		}
		takerHosts = append(takerHosts, host)
	}
	for _, host := range returning {
		if !slices.Contains(takerHosts, host) {
			takerHosts = append(takerHosts, host)
		}
	}
	if err := h.move(applyCtx, &giver, taker, movingFromGiver, giverHosts, takerHosts, c.ToName, c.FromName); err != nil {
		return err
	}

	prov := h.provider()
	rb := h.newRollback()
	rb.restoreProxy = func(rbCtx context.Context) error {
		return h.moveBack(rbCtx, services, c.FromName)
	}
	reconcileDNS := fromAuto && prov.Configured()
	ensuredStates := map[string]models.DomainState{}
	if reconcileDNS && len(returning) > 0 {
		for _, host := range returning {
			tr, err := prov.TransferDomain(applyCtx, c.ToName, c.FromName, host)
			rb.recordTransfer(prov, c.ToName, c.FromName, host, tr)
			if err != nil {
				rbErrs := rb.run()
				var cf *cloudflare.Error
				if errors.As(err, &cf) {
					return withRollbackErrors(Failed("Cloudflare said no while moving the hosts' records: "+cf.Msg), rbErrs)
				}
				return withRollbackErrors(err, rbErrs)
			}
			switch tr.Action {
			case dns.TransferMissing, dns.TransferNoZone:
				if toAuto && fromPresent {
					res := prov.EnsureDomain(applyCtx, from, host)
					if res.NeedsRollback() {
						hName, ensureRes := host, res
						rb.addDNS("rollback DNS "+hName, func(rbCtx context.Context) error {
							return ensureRes.Rollback(rbCtx, prov, from, hName)
						})
					}
					if !dnsOK(res.State.State) && res.State.State != "ZONE NOT IN CLOUDFLARE YET" {
						msg := res.State.State
						if res.State.Reason != "" {
							msg += ": " + res.State.Reason
						}
						return withRollbackErrors(Failed("Cloudflare said no while restoring "+host+": "+msg), rb.run())
					}
					ensuredStates[host] = res.State
				} else if !toAuto {
					if tr.Action == dns.TransferNoZone {
						labels := strings.Split(host, ".")
						apex := strings.Join(labels[max(len(labels)-2, 0):], ".")
						ensuredStates[host] = models.DomainState{
							State:  "ZONE NOT IN CLOUDFLARE YET",
							Reason: "Add " + apex + " to Cloudflare (adding a zone is manual), then run houston cloudflare repair",
						}
					} else if base != "" && strings.HasSuffix(host, "."+base) && h.Installation.DnsMode != "per_host" {
						ensuredStates[host] = models.DomainState{State: "WILDCARD"}
					} else {
						ensuredStates[host] = models.DomainState{
							State:  "MANUAL",
							Reason: c.ToName + " had Cloudflare auto-config off; no DNS record exists in Cloudflare (run houston cloudflare repair to create it)",
						}
					}
				}
			case dns.TransferMoved, dns.TransferAlreadyOwned:
				if !toAuto && tr.Drifted {
					ensuredStates[host] = models.DomainState{
						State:  "MANUAL",
						Reason: c.ToName + " had Cloudflare auto-config off; existing DNS record doesn't point to this server's tunnel (run houston cloudflare repair to update it)",
					}
				}
			case dns.TransferUnchanged:
				if !toAuto {
					ensuredStates[host] = models.DomainState{
						State:  "MANUAL",
						Reason: c.ToName + " had Cloudflare auto-config off; existing DNS record wasn't changed (run houston cloudflare repair to check it)",
					}
				}
			}
		}
	}

	doneAt := h.now()
	beforeFrom := beforeDomainsParams(from)
	beforeTo := beforeDomainsParams(to)
	beforeCopy := models.SetHandedOverParams{
		HandedOver:             c.HandedOver,
		HandedOverAt:           c.HandedOverAt,
		ForcedDefaultSubdomain: c.ForcedDefaultSubdomain,
		UpdatedAt:              c.UpdatedAt,
		ID:                     c.ID,
	}
	restoreForcedDefault := fromPresent && c.ForcedDefaultSubdomain && base != "" && !slices.Contains(taker.Hosts, from.Host(base))
	fromMaint := fromPresent && from.MaintenanceSince.Valid
	toMaint := toPresent && to.MaintenanceSince.Valid
	err = h.DB.Tx(applyCtx, func(tx *db.Tx) error {
		tq := models.New(tx)
		if fromPresent && len(returning) > 0 {
			nextDomains, nextDefault, nextStates := restoreHosts(from, to, toPresent, base, returning, ensuredStates, reconcileDNS, restoreForcedDefault)
			updatedFrom, err := tq.SetDomains(applyCtx, models.SetDomainsParams{
				Domains:              models.Names{V: nextDomains},
				DefaultSubdomain:     nextDefault,
				CloudflareAutoConfig: from.CloudflareAutoConfig,
				DomainStates:         models.DomainStates{V: nextStates},
				UpdatedAt:            doneAt,
				ID:                   from.ID,
			})
			if err != nil {
				return err
			}
			fromMaint = fromMaint || updatedFrom.MaintenanceSince.Valid
		}
		if toPresent && len(returning) > 0 {
			nextDomains, nextDefault, _, nextStates, err := planHostRemoval(applyCtx, tq, to, base, returning, false)
			if err != nil {
				return err
			}
			updatedTo, err := tq.SetDomains(applyCtx, models.SetDomainsParams{
				Domains:              models.Names{V: nextDomains},
				DefaultSubdomain:     nextDefault,
				CloudflareAutoConfig: to.CloudflareAutoConfig,
				DomainStates:         models.DomainStates{V: nextStates},
				UpdatedAt:            doneAt,
				ID:                   to.ID,
			})
			if err != nil {
				return err
			}
			toMaint = toMaint || updatedTo.MaintenanceSince.Valid
		}
		nextHandedOverAt := sql.NullTime{}
		if !clearHandedOverAt {
			nextHandedOverAt = c.HandedOverAt
		}
		return tq.SetHandedOver(applyCtx, models.SetHandedOverParams{
			HandedOver:             models.Names{V: []string{}},
			HandedOverAt:           nextHandedOverAt,
			ForcedDefaultSubdomain: false,
			UpdatedAt:              doneAt,
			ID:                     c.ID,
		})
	})
	if err != nil {
		return withRollbackErrors(err, rb.run())
	}
	if len(returning) > 0 && (fromMaint || toMaint) && prov.Configured() {
		rb.restoreDB = func(rbCtx context.Context) error {
			return h.DB.Tx(rbCtx, func(tx *db.Tx) error {
				tq := models.New(tx)
				if fromPresent {
					if _, err := tq.SetDomains(rbCtx, beforeFrom); err != nil {
						return err
					}
				}
				if toPresent {
					if _, err := tq.SetDomains(rbCtx, beforeTo); err != nil {
						return err
					}
				}
				return tq.SetHandedOver(rbCtx, beforeCopy)
			})
		}
		rb.restoreRoutes = func(rbCtx context.Context) error {
			return prov.PushRoutes(rbCtx, models.New(h.DB.Read), h.Services)
		}
		if err := prov.PushRoutes(applyCtx, models.New(h.DB.Read), h.Services); err != nil {
			rbErrs := rb.run()
			var cf *cloudflare.Error
			if errors.As(err, &cf) {
				return withRollbackErrors(Failed("Cloudflare said no while updating maintenance routes: "+cf.Msg), rbErrs)
			}
			return withRollbackErrors(err, rbErrs)
		}
	}
	return nil
}

func beforeDomainsParams(p models.Project) models.SetDomainsParams {
	return models.SetDomainsParams{
		Domains:              p.Domains,
		DefaultSubdomain:     p.DefaultSubdomain,
		CloudflareAutoConfig: p.CloudflareAutoConfig,
		DomainStates:         p.DomainStates,
		UpdatedAt:            p.UpdatedAt,
		ID:                   p.ID,
	}
}

func planHostRemoval(ctx context.Context, q *models.Queries, p models.Project, base string, drop []string, requireNonEmpty bool) ([]string, bool, bool, map[string]models.DomainState, error) {
	kept, defaultSub, states := removeHosts(p, base, drop)
	if defaultSub || len(kept) > 0 {
		return kept, defaultSub, false, states, nil
	}
	own := ""
	if base != "" {
		own = p.Host(base)
	}
	if own == "" || slices.Contains(drop, own) {
		if requireNonEmpty {
			return nil, false, false, nil, Failed(p.Name + " would have no hostnames left after handover")
		}
		return kept, false, false, states, nil
	}
	owner, err := hostOwnerElsewhere(ctx, q, p.ID, base, own)
	if err != nil {
		return nil, false, false, nil, err
	}
	if owner != "" {
		if requireNonEmpty {
			return nil, false, false, nil, Failed("handover would leave " + p.Name + " with no hostnames, and " + own + " already belongs to project " + owner)
		}
		return kept, false, false, states, nil
	}
	states[own] = models.DomainState{
		State:  models.DomainStateNotLive,
		Reason: "fallback after handover; deploy " + p.Name + " to serve it or add a custom domain",
	}
	return kept, true, !p.DefaultSubdomain, states, nil
}

func hostOwnerElsewhere(ctx context.Context, q *models.Queries, selfID int64, base, host string) (string, error) {
	owners, err := models.HostOwners(ctx, q, base, selfID)
	if err != nil {
		return "", err
	}
	return owners[host], nil
}

func removeHosts(p models.Project, base string, drop []string) ([]string, bool, map[string]models.DomainState) {
	defaultSub := p.DefaultSubdomain
	if base != "" && defaultSub && slices.Contains(drop, p.Host(base)) {
		defaultSub = false
	}
	kept := []string{}
	for _, d := range p.CustomDomains(base) {
		if !slices.Contains(drop, d) {
			kept = append(kept, d)
		}
	}
	states := map[string]models.DomainState{}
	maps.Copy(states, p.DomainStates.V)
	for _, h := range drop {
		delete(states, h)
	}
	return kept, defaultSub, states
}

func restoreHosts(from, to models.Project, toPresent bool, base string, hosts []string, ensured map[string]models.DomainState, managed, restoreForcedDefault bool) ([]string, bool, map[string]models.DomainState) {
	defaultSub := from.DefaultSubdomain
	own := ""
	if base != "" {
		own = from.Host(base)
	}
	custom := slices.Clone(from.CustomDomains(base))
	states := map[string]models.DomainState{}
	maps.Copy(states, from.DomainStates.V)
	for _, h := range hosts {
		if own != "" && h == own {
			defaultSub = true
			if st, ok := ensured[h]; ok && !dnsOK(st.State) {
				states[h] = st
			} else {
				delete(states, h)
			}
			continue
		}
		if !slices.Contains(custom, h) {
			custom = append(custom, h)
		}
		if st, ok := ensured[h]; ok {
			states[h] = st
		} else if !from.CloudflareAutoConfig {
			states[h] = models.DomainState{State: "MANUAL", Reason: "Cloudflare auto-config is off; manage DNS yourself"}
		} else if toPresent && to.CloudflareAutoConfig && to.DomainStates.V[h].State != "" {
			states[h] = to.DomainStates.V[h]
		} else if managed {
			states[h] = models.DomainState{State: "DNS OK"}
		} else {
			states[h] = models.DomainState{State: "MANUAL", Reason: "Cloudflare isn't connected"}
		}
	}
	if restoreForcedDefault && len(custom) > 0 {
		defaultSub = false
		if own != "" {
			delete(states, own)
		}
	}
	return custom, defaultSub, states
}

func dnsOK(state string) bool {
	return state == "DNS OK" || state == "DNS PENDING" || state == "WILDCARD"
}

type rollbackStep struct {
	name string
	do   func(context.Context) error
}

type rollbackState struct {
	log           *slog.Logger
	restoreDB     func(context.Context) error
	restoreRoutes func(context.Context) error
	restoreProxy  func(context.Context) error
	dnsSteps      []rollbackStep
}

func (h Handover) newRollback() *rollbackState {
	return &rollbackState{log: h.Log}
}

func (r *rollbackState) addDNS(name string, fn func(context.Context) error) {
	if fn != nil {
		r.dnsSteps = append(r.dnsSteps, rollbackStep{name: name, do: fn})
	}
}

func (r *rollbackState) recordTransfer(prov dns.Provider, fromProject, toProject, host string, tr dns.TransferResult) {
	if !tr.NeedsRollback() {
		return
	}
	r.addDNS("rollback DNS "+host, func(rbCtx context.Context) error {
		return tr.Rollback(rbCtx, prov, fromProject, toProject, host)
	})
}

func (r *rollbackState) run() []string {
	if r.restoreDB == nil && r.restoreRoutes == nil && r.restoreProxy == nil && len(r.dnsSteps) == 0 {
		return nil
	}
	rbCtx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
	defer cancel()
	var errs []string
	execStep := func(name string, fn func(context.Context) error) {
		if fn == nil {
			return
		}
		if err := fn(rbCtx); err != nil {
			if r.log != nil {
				r.log.Error("handover rollback failed", "step", name, "err", err)
			}
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
		}
	}
	execStep("restore DB", r.restoreDB)
	execStep("restore routes", r.restoreRoutes)
	for i := len(r.dnsSteps) - 1; i >= 0; i-- {
		execStep(r.dnsSteps[i].name, r.dnsSteps[i].do)
	}
	execStep("restore kamal-proxy", r.restoreProxy)
	return errs
}

func withRollbackErrors(err error, rbErrs []string) error {
	if len(rbErrs) == 0 {
		return err
	}
	joined := strings.Join(rbErrs, "; ")
	var failed Failed
	if errors.As(err, &failed) {
		return Failed(fmt.Sprintf("%s; rollback failed (%s)", failed, joined))
	}
	return fmt.Errorf("%w; rollback failed (%s)", err, joined)
}

func (h Handover) move(ctx context.Context, giver *kamalproxy.Service, taker kamalproxy.Service, shared, giverHosts, takerHosts []string, giverName, from string) error {
	var steps []string
	if len(shared) > 0 {
		steps = append(steps, kamalproxy.DeployCommand(catchAll, taker, nil))
	}
	if giver != nil && len(shared) > 0 {
		hosts := giverHosts
		if len(hosts) == 0 {
			hosts = []string{models.Placeholder(giverName)}
		}
		steps = append(steps, kamalproxy.DeployCommand(giver.Name, *giver, hosts))
	}
	steps = append(steps, kamalproxy.DeployCommand(taker.Name, taker, takerHosts))
	if len(shared) > 0 {
		steps = append(steps, "kamal-proxy remove "+catchAll)
	}
	ran := h.Docker.Run(ctx, []string{"exec", "kamal-proxy", "sh", "-c", strings.Join(steps, " && ")}, dockercmd.Opts{Timeout: 2 * time.Minute})
	if ran.OK {
		return nil
	}
	var rbErrs []string
	if giver != nil {
		rb := h.newRollback()
		rb.restoreProxy = func(rbCtx context.Context) error {
			return h.moveBack(rbCtx, map[string]kamalproxy.Service{giver.Name: *giver, taker.Name: taker}, from)
		}
		rbErrs = rb.run()
	}
	lines := strings.Split(strings.TrimSpace(ran.Output), "\n")
	msg := strings.TrimSpace(strings.Join(lines[max(0, len(lines)-3):], "\n"))
	if len(msg) > 500 {
		msg = msg[:497] + "..."
	}
	return withRollbackErrors(Failed("kamal-proxy didn't move the hosts: "+msg), rbErrs)
}

func (h Handover) moveBack(ctx context.Context, services map[string]kamalproxy.Service, from string) error {
	names := make([]string, 0, len(services))
	for name := range services {
		names = append(names, name)
	}
	slices.Sort(names)
	last := func(name string) int {
		if name == from+"-web" {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(names, func(a, b string) int { return last(a) - last(b) })
	var steps []string
	for _, name := range names {
		steps = append(steps, kamalproxy.DeployCommand(name, services[name], services[name].Hosts))
	}
	steps = append(steps, "kamal-proxy remove "+catchAll+" 2>/dev/null", "true")
	ran := h.Docker.Run(ctx, []string{"exec", "kamal-proxy", "sh", "-c", strings.Join(steps, "; ")}, dockercmd.Opts{Timeout: 2 * time.Minute})
	if ran.OK {
		return nil
	}
	return errors.New(strings.TrimSpace(ran.Output))
}
