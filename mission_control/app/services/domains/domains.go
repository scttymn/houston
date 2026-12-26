package domains

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/live"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/kamalproxy"
)

const (
	manualOffReason          = "Cloudflare auto-config is off; manage DNS yourself"
	manualDisconnectedReason = "Cloudflare isn't connected"
	defaultApplyTimeout      = 3 * time.Minute
	defaultRollbackTimeout   = time.Minute
)

type NotFound struct{ Msg string }

func (e NotFound) Error() string { return e.Msg }

type Busy struct{ Msg string }

func (e Busy) Error() string { return e.Msg }

type Failed struct{ Msg string }

func (e Failed) Error() string { return e.Msg }

type Entry struct {
	Host    string  `json:"host"`
	Default bool    `json:"default"`
	State   string  `json:"state"`
	Reason  *string `json:"reason"`
}

type Summary struct {
	DefaultSubdomain     bool     `json:"default_subdomain"`
	DefaultHost          string   `json:"default_host"`
	CloudflareAutoConfig bool     `json:"cloudflare_auto_config"`
	CloudflareConnected  bool     `json:"cloudflare_connected"`
	Hosts                []string `json:"hosts"`
	Domains              []Entry  `json:"domains"`
}

type Manager struct {
	DB              *db.DB
	Docker          dockercmd.Runner
	Cloudflare      string
	Services        dns.Services
	Provider        func(models.Installation) dns.Provider
	Live            *live.Hub
	Board           string
	Log             *slog.Logger
	Now             func() time.Time
	ApplyTimeout    time.Duration
	RollbackTimeout time.Duration
}

var mutationMu sync.Mutex

func (m Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m Manager) provider(inst models.Installation) dns.Provider {
	if m.Provider != nil {
		return m.Provider(inst)
	}
	return dns.DNS{Installation: inst, API: m.Cloudflare}
}

func (m Manager) proxy() kamalproxy.Proxy {
	return kamalproxy.Proxy{Docker: m.Docker}
}

func (m Manager) applyTimeout() time.Duration {
	if m.ApplyTimeout > 0 {
		return m.ApplyTimeout
	}
	return defaultApplyTimeout
}

func (m Manager) rollbackTimeout() time.Duration {
	if m.RollbackTimeout > 0 {
		return m.RollbackTimeout
	}
	return defaultRollbackTimeout
}

func (m Manager) newApplyContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), m.applyTimeout())
}

func (m Manager) refresh() {
	if m.Live != nil && m.Board != "" {
		m.Live.Refresh(m.Board, "")
	}
}

type rollbackStep struct {
	name string
	do   func(context.Context) error
}

type rollbackState struct {
	log           *slog.Logger
	timeout       time.Duration
	restoreDB     func(context.Context) error
	restoreRoutes func(context.Context) error
	restoreProxy  func(context.Context) error
	dnsSteps      []rollbackStep
}

func (m Manager) newRollback() *rollbackState {
	return &rollbackState{log: m.Log, timeout: m.rollbackTimeout()}
}

func (r *rollbackState) addDNS(name string, fn func(context.Context) error) {
	if fn != nil {
		r.dnsSteps = append(r.dnsSteps, rollbackStep{name: name, do: fn})
	}
}

func (r *rollbackState) recordEnsure(prov dns.Provider, p models.Project, host string, res dns.PointResult) {
	if host == "" || !res.NeedsRollback() {
		return
	}
	r.addDNS("rollback DNS "+host, func(rbCtx context.Context) error {
		return res.Rollback(rbCtx, prov, p, host)
	})
}

func (r *rollbackState) recordRemove(prov dns.Provider, p models.Project, host string, res dns.RemoveResult) {
	if host == "" || !res.NeedsRollback() {
		return
	}
	r.addDNS("restore DNS "+host, func(rbCtx context.Context) error {
		return res.Rollback(rbCtx, prov, p, host)
	})
}

func (r *rollbackState) run() []string {
	if r.restoreDB == nil && r.restoreRoutes == nil && r.restoreProxy == nil && len(r.dnsSteps) == 0 {
		return nil
	}
	rbCtx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	var errs []string
	execStep := func(name string, fn func(context.Context) error) {
		if fn == nil {
			return
		}
		if err := fn(rbCtx); err != nil {
			if r.log != nil {
				r.log.Error("domain mutation rollback failed", "step", name, "err", err)
			}
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
		}
	}
	execStep("restore DB", r.restoreDB)
	execStep("restore routes", r.restoreRoutes)
	execStep("restore kamal-proxy", r.restoreProxy)
	for i := len(r.dnsSteps) - 1; i >= 0; i-- {
		execStep(r.dnsSteps[i].name, r.dnsSteps[i].do)
	}
	return errs
}

func withRollbackErrors(err error, rbErrs []string) error {
	if len(rbErrs) == 0 {
		return err
	}
	joined := strings.Join(rbErrs, "; ")
	var failed Failed
	if errors.As(err, &failed) {
		return Failed{Msg: fmt.Sprintf("%s; rollback failed (%s)", failed.Msg, joined)}
	}
	return Failed{Msg: fmt.Sprintf("%v; rollback failed (%s)", err, joined)}
}

func (m Manager) Summary(ctx context.Context, inst models.Installation, p models.Project) (Summary, error) {
	served, err := models.New(m.DB.Read).ProjectHasServed(ctx, p.ID)
	if err != nil {
		return Summary{}, err
	}
	base := inst.BaseDomain
	defaultHost := ""
	if base != "" {
		defaultHost = p.Host(base)
	}
	connected := m.provider(inst).Configured()
	hosts := p.Hostnames(base)
	entries := make([]Entry, 0, len(hosts))
	for _, h := range hosts {
		isDefault := defaultHost != "" && h == defaultHost
		entries = append(entries, resolveEntry(inst, p, h, isDefault, served, connected))
	}
	return Summary{
		DefaultSubdomain:     p.DefaultSubdomain,
		DefaultHost:          defaultHost,
		CloudflareAutoConfig: p.CloudflareAutoConfig,
		CloudflareConnected:  connected,
		Hosts:                hosts,
		Domains:              entries,
	}, nil
}

func resolveEntry(inst models.Installation, p models.Project, host string, isDefault, served, connected bool) Entry {
	var state, reason string
	switch {
	case p.DomainStates.V[host].State == models.DomainStateNotLive:
		st := p.DomainStates.V[host]
		state, reason = st.State, st.Reason
	case !p.CloudflareAutoConfig:
		state, reason = "MANUAL", manualOffReason
	case isDefault && inst.DnsMode != "per_host":
		state = "WILDCARD"
	case p.DomainStates.V[host].State != "":
		st := p.DomainStates.V[host]
		state, reason = st.State, st.Reason
	case !served:
		state, reason = "AFTER FIRST GO", afterFirstGoReason(p.Name)
	case !connected:
		state, reason = "MANUAL", manualDisconnectedReason
	case isDefault:
		state = "DNS OK"
	}
	e := Entry{Host: host, Default: isDefault, State: state}
	if reason != "" {
		e.Reason = &reason
	}
	return e
}

func (m Manager) loadForMutation(ctx context.Context, projectID int64) (models.Project, models.Installation, bool, models.DomainLease, error) {
	var (
		p      models.Project
		inst   models.Installation
		served bool
		lease  models.DomainLease
	)
	err := m.DB.Tx(ctx, func(tx *db.Tx) error {
		q := models.New(tx)
		var err error
		p, err = q.ProjectByID(ctx, projectID)
		if errors.Is(err, sql.ErrNoRows) {
			return NotFound{Msg: "no such project"}
		}
		if err != nil {
			return err
		}
		inst, err = q.CurrentInstallation(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if updating, err := q.UpdateRunning(ctx); err != nil {
			return err
		} else if updating {
			return Busy{Msg: "Houston is updating; wait for the update"}
		}
		deleting, err := models.Deleting(ctx, q, p.ID)
		if err != nil {
			return err
		}
		if deleting {
			return Busy{Msg: p.Name + " is being deleted"}
		}
		activeCopy, err := q.ActiveCopyFrom(ctx, sql.NullInt64{Int64: p.ID, Valid: true})
		if err == nil {
			return Busy{Msg: fmt.Sprintf("%s is being copied to %s; wait for the copy", p.Name, activeCopy.ToName)}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		busy, err := q.BusyDeploy(ctx, p.ID)
		if err == nil {
			what := "deploy"
			if busy.Restore() {
				what = "restore"
			}
			return Busy{Msg: fmt.Sprintf("%s #%d is %s; wait for #%d", what, busy.Number, busy.StatusWords(), busy.Number)}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		served, err = q.ProjectHasServed(ctx, p.ID)
		if err != nil {
			return err
		}
		var ok bool
		lease, ok, err = models.AcquireDomainLease(ctx, q, p.ID, m.now())
		if err != nil {
			return err
		}
		if !ok {
			return Busy{Msg: p.Name + "'s domains are being updated; wait for it"}
		}
		return nil
	})
	if err != nil {
		return models.Project{}, models.Installation{}, false, models.DomainLease{}, err
	}
	return p, inst, served, lease, nil
}

func (m Manager) saveDomainsTx(ctx context.Context, selfID int64, base string, checkHosts []string, params models.SetDomainsParams) (models.Project, error) {
	var updated models.Project
	err := m.DB.Tx(ctx, func(tx *db.Tx) error {
		q := models.New(tx)
		for _, host := range checkHosts {
			if host == "" {
				continue
			}
			if err := checkCrossProjectOwner(ctx, q, selfID, base, host); err != nil {
				return err
			}
		}
		var err error
		updated, err = q.SetDomains(ctx, params)
		return err
	})
	return updated, err
}

func (m Manager) AddDomain(ctx context.Context, projectID int64, rawDomain string) (models.Project, error) {
	mutationMu.Lock()
	defer mutationMu.Unlock()

	p, inst, served, lease, err := m.loadForMutation(ctx, projectID)
	if err != nil {
		return models.Project{}, err
	}
	defer func() { _ = models.ReleaseDomainLease(m.DB, lease) }()
	d, ok := models.NormalizeDomain(rawDomain)
	if !ok {
		return models.Project{}, models.Refused{Msg: fmt.Sprintf("%q isn't a valid hostname", rawDomain)}
	}
	base := inst.BaseDomain
	if base != "" && d == p.Host(base) {
		return models.Project{}, models.Refused{Msg: fmt.Sprintf("%s is %s's default subdomain; turn default_subdomain on instead", d, p.Name)}
	}
	if isReservedHost(d, base) {
		return models.Project{}, models.Refused{Msg: fmt.Sprintf("%s is reserved for Houston", d)}
	}
	custom := p.CustomDomains(base)
	if slices.Contains(custom, d) {
		return models.Project{}, models.Refused{Msg: fmt.Sprintf("%s is already on %s", d, p.Name)}
	}
	if err := checkCrossProjectOwner(ctx, models.New(m.DB.Read), p.ID, base, d); err != nil {
		return models.Project{}, err
	}
	nextDomains := append(slices.Clone(custom), d)
	nextStates := cloneStates(p.DomainStates.V)
	applyCtx, cancel := m.newApplyContext(ctx)
	defer cancel()
	return m.applyAddHost(applyCtx, inst, p, served, d, true, nextDomains, p.DefaultSubdomain, nextStates)
}

func (m Manager) RemoveDomain(ctx context.Context, projectID int64, rawDomain string) (models.Project, error) {
	mutationMu.Lock()
	defer mutationMu.Unlock()

	p, inst, served, lease, err := m.loadForMutation(ctx, projectID)
	if err != nil {
		return models.Project{}, err
	}
	defer func() { _ = models.ReleaseDomainLease(m.DB, lease) }()
	d := strings.TrimSpace(strings.ToLower(rawDomain))
	base := inst.BaseDomain
	if base != "" && d == p.Host(base) {
		return models.Project{}, models.Refused{Msg: fmt.Sprintf("%s is %s's default subdomain; turn default_subdomain off instead", d, p.Name)}
	}
	custom := p.CustomDomains(base)
	if !slices.Contains(custom, d) {
		return models.Project{}, NotFound{Msg: fmt.Sprintf("%s isn't on %s", d, p.Name)}
	}
	if !p.DefaultSubdomain && len(custom) <= 1 {
		return models.Project{}, models.Refused{Msg: "can't remove last domain while default_subdomain is off"}
	}
	nextDomains := make([]string, 0, len(custom)-1)
	for _, c := range custom {
		if c != d {
			nextDomains = append(nextDomains, c)
		}
	}
	nextStates := cloneStates(p.DomainStates.V)
	delete(nextStates, d)
	applyCtx, cancel := m.newApplyContext(ctx)
	defer cancel()
	return m.applyRemoveHost(applyCtx, inst, p, served, d, nextDomains, p.DefaultSubdomain, nextStates)
}

func (m Manager) SetDefaultSubdomain(ctx context.Context, projectID int64, enabled bool) (models.Project, error) {
	return m.UpdateSettings(ctx, projectID, &enabled, nil)
}

func (m Manager) SetCloudflareAutoConfig(ctx context.Context, projectID int64, enabled bool) (models.Project, error) {
	return m.UpdateSettings(ctx, projectID, nil, &enabled)
}

func (m Manager) UpdateSettings(ctx context.Context, projectID int64, defaultSubdomain, cloudflareAutoConfig *bool) (models.Project, error) {
	mutationMu.Lock()
	defer mutationMu.Unlock()

	p, inst, served, lease, err := m.loadForMutation(ctx, projectID)
	if err != nil {
		return models.Project{}, err
	}
	defer func() { _ = models.ReleaseDomainLease(m.DB, lease) }()
	nextDefault := p.DefaultSubdomain
	if defaultSubdomain != nil {
		nextDefault = *defaultSubdomain
	}
	nextAuto := p.CloudflareAutoConfig
	if cloudflareAutoConfig != nil {
		nextAuto = *cloudflareAutoConfig
	}
	base := inst.BaseDomain
	own := ""
	if base != "" {
		own = p.Host(base)
	}
	custom := p.CustomDomains(base)
	if !nextDefault && len(custom) == 0 {
		return models.Project{}, models.Refused{Msg: "add a custom domain before turning default_subdomain off"}
	}
	if nextDefault && !p.DefaultSubdomain && own != "" {
		if err := checkCrossProjectOwner(ctx, models.New(m.DB.Read), p.ID, base, own); err != nil {
			return models.Project{}, err
		}
	}
	defaultChanged := nextDefault != p.DefaultSubdomain
	autoChanged := nextAuto != p.CloudflareAutoConfig
	if !defaultChanged && !autoChanged {
		return p, nil
	}
	applyCtx, cancel := m.newApplyContext(ctx)
	defer cancel()
	if !autoChanged {
		nextStates := cloneStates(p.DomainStates.V)
		if own != "" {
			delete(nextStates, own)
		}
		if !nextDefault {
			removeHost := ""
			if inst.DnsMode == "per_host" {
				removeHost = own
			}
			return m.applyRemoveHost(applyCtx, inst, p, served, removeHost, custom, false, nextStates)
		}
		return m.applyAddHost(applyCtx, inst, p, served, own, false, custom, true, nextStates)
	}
	return m.applyAutoConfigChange(applyCtx, inst, p, served, own, custom, nextDefault, nextAuto, defaultChanged)
}

func (m Manager) applyAutoConfigChange(ctx context.Context, inst models.Installation, p models.Project, served bool, own string, custom []string, nextDefault, nextAuto, defaultChanged bool) (models.Project, error) {
	before := beforeParams(p)
	read := models.New(m.DB.Read)
	write := models.New(m.DB.Write)
	prov := m.provider(inst)
	rb := m.newRollback()

	nextStates := map[string]models.DomainState{}
	defaultNotLive := !defaultChanged && nextDefault && own != "" && p.DomainStates.V[own].State == models.DomainStateNotLive
	if defaultNotLive {
		nextStates[own] = p.DomainStates.V[own]
	}
	markInitialized := false
	switch {
	case !nextAuto:
		for _, d := range custom {
			nextStates[d] = models.DomainState{State: "MANUAL", Reason: manualOffReason}
		}
	case !served:
		for _, d := range custom {
			nextStates[d] = models.DomainState{State: "AFTER FIRST GO", Reason: afterFirstGoReason(p.Name)}
		}
	case !prov.Configured():
		for _, d := range custom {
			nextStates[d] = models.DomainState{State: "MANUAL", Reason: manualDisconnectedReason}
		}
	default:
		if nextDefault && !defaultNotLive && inst.DnsMode == "per_host" && own != "" {
			res := prov.EnsureDomain(ctx, p, own)
			rb.recordEnsure(prov, p, own, res)
			if !dnsOK(res.State.State) {
				return models.Project{}, withRollbackErrors(dnsFailure(own, res.State), rb.run())
			}
		}
		for _, d := range custom {
			res := prov.EnsureDomain(ctx, p, d)
			rb.recordEnsure(prov, p, d, res)
			if !dnsOK(res.State.State) {
				return models.Project{}, withRollbackErrors(dnsFailure(d, res.State), rb.run())
			}
			nextStates[d] = res.State
		}
		markInitialized = true
	}

	if defaultChanged && served {
		nextHosts := liveProxyHosts(p.Name, inst.BaseDomain, custom, nextDefault, nextStates)
		rollbackProxy, err := m.updateProxyHosts(ctx, p.Name, nextHosts, "")
		rb.restoreProxy = rollbackProxy
		if err != nil {
			return models.Project{}, withRollbackErrors(err, rb.run())
		}
	}
	var checkHosts []string
	if defaultChanged && nextDefault && own != "" {
		checkHosts = []string{own}
	}
	updated, err := m.saveDomainsTx(ctx, p.ID, inst.BaseDomain, checkHosts, models.SetDomainsParams{
		Domains:              models.Names{V: custom},
		DefaultSubdomain:     nextDefault,
		CloudflareAutoConfig: nextAuto,
		DomainStates:         models.DomainStates{V: nextStates},
		UpdatedAt:            m.now(),
		ID:                   p.ID,
	})
	if err != nil {
		return models.Project{}, withRollbackErrors(err, rb.run())
	}
	rb.restoreDB = func(rbCtx context.Context) error {
		_, err := write.SetDomains(rbCtx, before)
		return err
	}
	if defaultChanged && (p.MaintenanceSince.Valid || updated.MaintenanceSince.Valid) && prov.Configured() {
		rb.restoreRoutes = func(rbCtx context.Context) error {
			return prov.PushRoutes(rbCtx, read, m.Services)
		}
		if err := prov.PushRoutes(ctx, read, m.Services); err != nil {
			return models.Project{}, withRollbackErrors(Failed{Msg: routeError(err)}, rb.run())
		}
	}
	if defaultChanged && !nextDefault && nextAuto && served && inst.DnsMode == "per_host" && own != "" && prov.Configured() {
		remRes, err := prov.RemoveDomain(ctx, p, own)
		if err != nil {
			rb.recordRemove(prov, p, own, remRes)
			return models.Project{}, withRollbackErrors(Failed{Msg: dnsRemoveError(own, err)}, rb.run())
		}
	}
	if markInitialized && !updated.DnsInitialized {
		if err := write.MarkDNSInitialized(ctx, models.MarkDNSInitializedParams{UpdatedAt: m.now(), ID: updated.ID}); err != nil {
			if m.Log != nil {
				m.Log.Warn("couldn't mark project DNS initialized", "project", updated.Name, "err", err)
			}
		} else {
			updated.DnsInitialized = true
		}
	}
	m.refresh()
	return updated, nil
}

func (m Manager) updateProxyHosts(ctx context.Context, projectName string, nextHosts []string, keepIfLive string) (func(context.Context) error, error) {
	services, err := m.proxy().ReadState(ctx)
	if err != nil {
		return nil, Failed{Msg: err.Error()}
	}
	svc, ok := services[projectName+"-web"]
	if !ok {
		return nil, nil
	}
	hosts := nextHosts
	if keepIfLive != "" && slices.Contains(svc.Hosts, keepIfLive) && !slices.Contains(hosts, keepIfLive) {
		hosts = append([]string{keepIfLive}, hosts...)
	}
	rollback := func(rbCtx context.Context) error {
		return m.proxy().SetHosts(rbCtx, svc.Name, svc, svc.Hosts)
	}
	if err := m.proxy().SetHosts(ctx, svc.Name, svc, hosts); err != nil {
		return rollback, Failed{Msg: err.Error()}
	}
	return rollback, nil
}

func (m Manager) PointFirstServe(ctx context.Context, inst models.Installation, p models.Project) error {
	applyCtx, cancel := m.newApplyContext(ctx)
	defer cancel()

	var (
		fresh  models.Project
		lease  models.DomainLease
		skip   bool
		leased bool
	)
	err := m.DB.Tx(applyCtx, func(tx *db.Tx) error {
		q := models.New(tx)
		var err error
		fresh, err = q.ProjectByID(applyCtx, p.ID)
		if errors.Is(err, sql.ErrNoRows) {
			skip = true
			return nil
		}
		if err != nil {
			return err
		}
		if fresh.DnsInitialized {
			skip = true
			return nil
		}
		if deleting, err := models.Deleting(applyCtx, q, fresh.ID); err != nil {
			return err
		} else if deleting {
			skip = true
			return nil
		}
		if pending, err := q.HasPendingCopyHandover(applyCtx, sql.NullInt64{Int64: fresh.ID, Valid: true}); err != nil {
			return err
		} else if pending {
			skip = true
			return nil
		}
		l, ok, err := models.AcquireDomainLease(applyCtx, q, fresh.ID, m.now())
		if err != nil {
			return err
		}
		if !ok {
			leased = true
			return nil
		}
		lease = l
		return nil
	})
	if err != nil || skip {
		return err
	}
	if leased {
		return Busy{Msg: p.Name + "'s domains are being updated; retry DNS initialization"}
	}
	defer func() { _ = models.ReleaseDomainLease(m.DB, lease) }()

	base := inst.BaseDomain
	if !fresh.CloudflareAutoConfig {
		if base != "" && fresh.DomainStates.V[fresh.Host(base)].State == models.DomainStateNotLive {
			states := cloneStates(fresh.DomainStates.V)
			delete(states, fresh.Host(base))
			if err := models.New(m.DB.Write).SetDomainStatesAndInitialized(applyCtx, models.SetDomainStatesAndInitializedParams{
				DomainStates:   models.DomainStates{V: states},
				DnsInitialized: true,
				UpdatedAt:      m.now(),
				ID:             fresh.ID,
			}); err != nil {
				return err
			}
			m.refresh()
			return nil
		}
		return models.New(m.DB.Write).MarkDNSInitialized(applyCtx, models.MarkDNSInitializedParams{UpdatedAt: m.now(), ID: fresh.ID})
	}
	prov := m.provider(inst)
	if !prov.Configured() {
		if base != "" && fresh.DomainStates.V[fresh.Host(base)].State == models.DomainStateNotLive {
			states := cloneStates(fresh.DomainStates.V)
			delete(states, fresh.Host(base))
			if err := models.New(m.DB.Write).SetDomainStates(applyCtx, models.SetDomainStatesParams{
				DomainStates: models.DomainStates{V: states},
				UpdatedAt:    m.now(),
				ID:           fresh.ID,
			}); err != nil {
				return err
			}
			m.refresh()
		}
		return nil
	}
	states := map[string]models.DomainState{}
	var transientErr error
	if fresh.DefaultSubdomain && inst.DnsMode == "per_host" && base != "" {
		own := fresh.Host(base)
		res := prov.EnsureDomain(applyCtx, fresh, own)
		if res.State.State == "CAN'T CHECK" {
			transientErr = dnsFailure(own, res.State)
		}
		if !dnsOK(res.State.State) {
			states[own] = res.State
		}
	}
	for _, d := range fresh.CustomDomains(base) {
		res := prov.EnsureDomain(applyCtx, fresh, d)
		states[d] = res.State
		if res.State.State == "CAN'T CHECK" && transientErr == nil {
			transientErr = dnsFailure(d, res.State)
		}
	}
	if err := models.New(m.DB.Write).SetDomainStatesAndInitialized(applyCtx, models.SetDomainStatesAndInitializedParams{
		DomainStates:   models.DomainStates{V: states},
		DnsInitialized: transientErr == nil,
		UpdatedAt:      m.now(),
		ID:             fresh.ID,
	}); err != nil {
		return err
	}
	m.refresh()
	return transientErr
}

func (m Manager) ActivateNotLiveDefault(ctx context.Context, inst models.Installation, p models.Project) error {
	if inst.BaseDomain == "" {
		return nil
	}
	applyCtx, cancel := m.newApplyContext(ctx)
	defer cancel()

	var (
		fresh  models.Project
		lease  models.DomainLease
		skip   bool
		leased bool
	)
	err := m.DB.Tx(applyCtx, func(tx *db.Tx) error {
		q := models.New(tx)
		var err error
		fresh, err = q.ProjectByID(applyCtx, p.ID)
		if errors.Is(err, sql.ErrNoRows) {
			skip = true
			return nil
		}
		if err != nil {
			return err
		}
		if !fresh.HasNotLiveDefault(inst.BaseDomain) {
			skip = true
			return nil
		}
		if deleting, err := models.Deleting(applyCtx, q, fresh.ID); err != nil {
			return err
		} else if deleting {
			skip = true
			return nil
		}
		l, ok, err := models.AcquireDomainLease(applyCtx, q, fresh.ID, m.now())
		if err != nil {
			return err
		}
		if !ok {
			leased = true
			return nil
		}
		lease = l
		return nil
	})
	if err != nil || skip {
		return err
	}
	if leased {
		return Busy{Msg: p.Name + "'s domains are being updated"}
	}
	defer func() { _ = models.ReleaseDomainLease(m.DB, lease) }()

	own := fresh.Host(inst.BaseDomain)
	states := cloneStates(fresh.DomainStates.V)
	delete(states, own)
	prov := m.provider(inst)
	if inst.DnsMode == "per_host" && fresh.CloudflareAutoConfig && prov.Configured() {
		res := prov.EnsureDomain(applyCtx, fresh, own)
		if res.State.State == "CAN'T CHECK" {
			return dnsFailure(own, res.State)
		}
		if !dnsOK(res.State.State) {
			states[own] = res.State
		}
	}
	if err := models.New(m.DB.Write).SetDomainStates(applyCtx, models.SetDomainStatesParams{
		DomainStates: models.DomainStates{V: states},
		UpdatedAt:    m.now(),
		ID:           fresh.ID,
	}); err != nil {
		return err
	}
	m.refresh()
	return nil
}

func (m Manager) applyAddHost(ctx context.Context, inst models.Installation, p models.Project, served bool, host string, recordState bool, nextDomains []string, nextDefault bool, nextStates map[string]models.DomainState) (models.Project, error) {
	before := beforeParams(p)
	read := models.New(m.DB.Read)
	write := models.New(m.DB.Write)
	prov := m.provider(inst)
	nextHosts := liveProxyHosts(p.Name, inst.BaseDomain, nextDomains, nextDefault, nextStates)
	rb := m.newRollback()

	if !served {
		if recordState {
			if !p.CloudflareAutoConfig {
				nextStates[host] = models.DomainState{State: "MANUAL", Reason: manualOffReason}
			} else {
				nextStates[host] = models.DomainState{State: "AFTER FIRST GO", Reason: afterFirstGoReason(p.Name)}
			}
		}
		updated, err := m.saveDomainsTx(ctx, p.ID, inst.BaseDomain, []string{host}, models.SetDomainsParams{
			Domains:              models.Names{V: nextDomains},
			DefaultSubdomain:     nextDefault,
			CloudflareAutoConfig: p.CloudflareAutoConfig,
			DomainStates:         models.DomainStates{V: nextStates},
			UpdatedAt:            m.now(),
			ID:                   p.ID,
		})
		if err != nil {
			return models.Project{}, err
		}
		rb.restoreDB = func(rbCtx context.Context) error {
			_, err := write.SetDomains(rbCtx, before)
			return err
		}
		if (p.MaintenanceSince.Valid || updated.MaintenanceSince.Valid) && prov.Configured() {
			rb.restoreRoutes = func(rbCtx context.Context) error {
				return prov.PushRoutes(rbCtx, read, m.Services)
			}
			if err := prov.PushRoutes(ctx, read, m.Services); err != nil {
				return models.Project{}, withRollbackErrors(Failed{Msg: routeError(err)}, rb.run())
			}
		}
		m.refresh()
		return updated, nil
	}

	if host != "" && p.CloudflareAutoConfig && prov.Configured() {
		dnsRes := prov.EnsureDomain(ctx, p, host)
		rb.recordEnsure(prov, p, host, dnsRes)
		if !dnsOK(dnsRes.State.State) {
			return models.Project{}, withRollbackErrors(dnsFailure(host, dnsRes.State), rb.run())
		}
		if recordState {
			nextStates[host] = dnsRes.State
		}
	} else if recordState {
		if !p.CloudflareAutoConfig {
			nextStates[host] = models.DomainState{State: "MANUAL", Reason: manualOffReason}
		} else {
			nextStates[host] = models.DomainState{State: "MANUAL", Reason: manualDisconnectedReason}
		}
	}

	rollbackProxy, err := m.updateProxyHosts(ctx, p.Name, nextHosts, notLiveDefaultHost(p.Name, inst.BaseDomain, nextDefault, nextStates))
	rb.restoreProxy = rollbackProxy
	if err != nil {
		return models.Project{}, withRollbackErrors(err, rb.run())
	}

	updated, err := m.saveDomainsTx(ctx, p.ID, inst.BaseDomain, []string{host}, models.SetDomainsParams{
		Domains:              models.Names{V: nextDomains},
		DefaultSubdomain:     nextDefault,
		CloudflareAutoConfig: p.CloudflareAutoConfig,
		DomainStates:         models.DomainStates{V: nextStates},
		UpdatedAt:            m.now(),
		ID:                   p.ID,
	})
	if err != nil {
		return models.Project{}, withRollbackErrors(err, rb.run())
	}
	rb.restoreDB = func(rbCtx context.Context) error {
		_, err := write.SetDomains(rbCtx, before)
		return err
	}
	if (p.MaintenanceSince.Valid || updated.MaintenanceSince.Valid) && prov.Configured() {
		rb.restoreRoutes = func(rbCtx context.Context) error {
			return prov.PushRoutes(rbCtx, read, m.Services)
		}
		if err := prov.PushRoutes(ctx, read, m.Services); err != nil {
			return models.Project{}, withRollbackErrors(Failed{Msg: routeError(err)}, rb.run())
		}
	}
	m.refresh()
	return updated, nil
}

func (m Manager) applyRemoveHost(ctx context.Context, inst models.Installation, p models.Project, served bool, host string, nextDomains []string, nextDefault bool, nextStates map[string]models.DomainState) (models.Project, error) {
	before := beforeParams(p)
	read := models.New(m.DB.Read)
	write := models.New(m.DB.Write)
	prov := m.provider(inst)
	rb := m.newRollback()

	if !served {
		updated, err := write.SetDomains(ctx, models.SetDomainsParams{
			Domains:              models.Names{V: nextDomains},
			DefaultSubdomain:     nextDefault,
			CloudflareAutoConfig: p.CloudflareAutoConfig,
			DomainStates:         models.DomainStates{V: nextStates},
			UpdatedAt:            m.now(),
			ID:                   p.ID,
		})
		if err != nil {
			return models.Project{}, err
		}
		rb.restoreDB = func(rbCtx context.Context) error {
			_, err := write.SetDomains(rbCtx, before)
			return err
		}
		if (p.MaintenanceSince.Valid || updated.MaintenanceSince.Valid) && prov.Configured() {
			rb.restoreRoutes = func(rbCtx context.Context) error {
				return prov.PushRoutes(rbCtx, read, m.Services)
			}
			if err := prov.PushRoutes(ctx, read, m.Services); err != nil {
				return models.Project{}, withRollbackErrors(Failed{Msg: routeError(err)}, rb.run())
			}
		}
		m.refresh()
		return updated, nil
	}

	if nextDefault && len(nextDomains) == 0 && p.HasNotLiveDefault(inst.BaseDomain) {
		own := p.Host(inst.BaseDomain)
		if inst.DnsMode == "per_host" && p.CloudflareAutoConfig && prov.Configured() {
			dnsRes := prov.EnsureDomain(ctx, p, own)
			rb.recordEnsure(prov, p, own, dnsRes)
			if !dnsOK(dnsRes.State.State) {
				return models.Project{}, withRollbackErrors(dnsFailure(own, dnsRes.State), rb.run())
			}
		}
		delete(nextStates, own)
	}

	nextHosts := liveProxyHosts(p.Name, inst.BaseDomain, nextDomains, nextDefault, nextStates)
	rollbackProxy, err := m.updateProxyHosts(ctx, p.Name, nextHosts, notLiveDefaultHost(p.Name, inst.BaseDomain, nextDefault, nextStates))
	rb.restoreProxy = rollbackProxy
	if err != nil {
		return models.Project{}, withRollbackErrors(err, rb.run())
	}

	updated, err := write.SetDomains(ctx, models.SetDomainsParams{
		Domains:              models.Names{V: nextDomains},
		DefaultSubdomain:     nextDefault,
		CloudflareAutoConfig: p.CloudflareAutoConfig,
		DomainStates:         models.DomainStates{V: nextStates},
		UpdatedAt:            m.now(),
		ID:                   p.ID,
	})
	if err != nil {
		return models.Project{}, withRollbackErrors(err, rb.run())
	}
	rb.restoreDB = func(rbCtx context.Context) error {
		_, err := write.SetDomains(rbCtx, before)
		return err
	}
	if (p.MaintenanceSince.Valid || updated.MaintenanceSince.Valid) && prov.Configured() {
		rb.restoreRoutes = func(rbCtx context.Context) error {
			return prov.PushRoutes(rbCtx, read, m.Services)
		}
		if err := prov.PushRoutes(ctx, read, m.Services); err != nil {
			return models.Project{}, withRollbackErrors(Failed{Msg: routeError(err)}, rb.run())
		}
	}
	if host != "" && p.CloudflareAutoConfig && prov.Configured() {
		remRes, err := prov.RemoveDomain(ctx, p, host)
		if err != nil {
			rb.recordRemove(prov, p, host, remRes)
			return models.Project{}, withRollbackErrors(Failed{Msg: dnsRemoveError(host, err)}, rb.run())
		}
	}
	m.refresh()
	return updated, nil
}

func checkCrossProjectOwner(ctx context.Context, q *models.Queries, selfID int64, base, host string) error {
	owners, err := models.HostOwners(ctx, q, base, selfID)
	if err != nil {
		return err
	}
	if owner, ok := owners[host]; ok {
		return models.Refused{Msg: fmt.Sprintf("%s already belongs to project %s", host, owner)}
	}
	return nil
}

func isReservedHost(host, base string) bool {
	if base == "" {
		return false
	}
	for _, r := range models.Reserved {
		if host == r+"."+base {
			return true
		}
	}
	return false
}

func buildHostnames(name, base string, custom []string, defaultSubdomain bool) []string {
	out := make([]string, 0, len(custom)+1)
	if defaultSubdomain && base != "" {
		out = append(out, name+"."+base)
	}
	return append(out, custom...)
}

func liveProxyHosts(name, base string, custom []string, defaultSubdomain bool, states map[string]models.DomainState) []string {
	hosts := buildHostnames(name, base, custom, defaultSubdomain)
	if notLiveDefaultHost(name, base, defaultSubdomain, states) != "" {
		hosts = slices.Clone(custom)
	}
	if len(hosts) == 0 {
		return []string{models.Placeholder(name)}
	}
	return hosts
}

func notLiveDefaultHost(name, base string, defaultSubdomain bool, states map[string]models.DomainState) string {
	if defaultSubdomain && base != "" {
		own := name + "." + base
		if states[own].State == models.DomainStateNotLive {
			return own
		}
	}
	return ""
}

func beforeParams(p models.Project) models.SetDomainsParams {
	return models.SetDomainsParams{
		Domains:              p.Domains,
		DefaultSubdomain:     p.DefaultSubdomain,
		CloudflareAutoConfig: p.CloudflareAutoConfig,
		DomainStates:         p.DomainStates,
		UpdatedAt:            p.UpdatedAt,
		ID:                   p.ID,
	}
}

func cloneStates(in map[string]models.DomainState) map[string]models.DomainState {
	out := map[string]models.DomainState{}
	maps.Copy(out, in)
	return out
}

func dnsOK(state string) bool {
	return state == "DNS OK" || state == "DNS PENDING" || state == "WILDCARD"
}

func afterFirstGoReason(project string) string {
	return "pointed here once a deploy of " + project + " is GO"
}

func dnsFailure(domain string, st models.DomainState) Failed {
	if st.Reason != "" {
		return Failed{Msg: st.State + ": " + st.Reason}
	}
	return Failed{Msg: domain + ": " + st.State}
}

func dnsRemoveError(domain string, err error) string {
	var cf *cloudflare.Error
	if errors.As(err, &cf) {
		return fmt.Sprintf("Cloudflare said no while removing %s: %s", domain, cf.Msg)
	}
	return fmt.Sprintf("couldn't remove DNS record for %s: %v", domain, err)
}

func routeError(err error) string {
	var cf *cloudflare.Error
	if errors.As(err, &cf) {
		return "Cloudflare said no while updating maintenance routes: " + cf.Msg
	}
	return "couldn't update maintenance routes: " + err.Error()
}
