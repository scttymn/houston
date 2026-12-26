package cfsettings

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/scttymn/gantry/crypt"
	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/dns"
)

const (
	StaleAfter = 5 * time.Minute
	timeout    = 5 * time.Second
	page       = 100
)

type Settings struct {
	DB       *db.DB
	API      string
	Services dns.Services
	Provider func(models.Installation) dns.Provider
	Now      func() time.Time

	mu   sync.Mutex
	kept map[string]View
}

func (s *Settings) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Settings) provider(inst models.Installation) dns.Provider {
	if s.Provider != nil {
		return s.Provider(inst)
	}
	return dns.DNS{Installation: inst, API: s.API}
}

type View struct {
	Tunnel        *Tunnel      `json:"tunnel"`
	Connections   []Connection `json:"connections"`
	Routes        []Route      `json:"routes"`
	MissingRoutes []Route      `json:"missing_routes"`
	Drift         bool         `json:"drift"`
	Records       []Record     `json:"records"`
	Problems      []string     `json:"problems"`
	CheckedAt     time.Time    `json:"-"`
}

type Tunnel struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Status    string     `json:"status"`
	CreatedAt *time.Time `json:"created_at"`
}

type Connection struct {
	Colo    string     `json:"colo"`
	Version string     `json:"version"`
	Origin  string     `json:"origin"`
	Since   *time.Time `json:"since"`
}

type Route struct {
	Hostname *string `json:"hostname"`
	Path     *string `json:"path"`
	Service  string  `json:"service"`
	Drift    bool    `json:"drift"`
}

type Record struct {
	Zone    string `json:"zone"`
	Name    string `json:"name"`
	Project string `json:"project"`
	Proxied bool   `json:"proxied"`
	Here    bool   `json:"here"`
}

func (v View) Stale(now time.Time) bool {
	return v.CheckedAt.IsZero() || v.CheckedAt.Before(now.Add(-StaleAfter))
}

func (s *Settings) client(token string) cloudflare.Client {
	return cloudflare.Client{Token: token, Base: s.API, HTTP: &http.Client{Timeout: timeout}}
}

func (s *Settings) Fetch(ctx context.Context, inst models.Installation, now time.Time) View {
	v := View{Connections: []Connection{}, Routes: []Route{}, MissingRoutes: []Route{}, Records: []Record{}, Problems: []string{}}
	c := s.client(inst.CloudflareApiToken.Reveal())
	part := func(name string, load func() error) {
		var cf *cloudflare.Error
		if err := load(); errors.As(err, &cf) {
			v.Problems = append(v.Problems, name+": "+cf.Msg)
		} else if err != nil {
			v.Problems = append(v.Problems, name+": "+err.Error())
		}
	}
	tunnelPath := "/accounts/" + inst.CloudflareAccountID + "/cfd_tunnel/" + inst.TunnelID
	part("tunnel", func() error { return s.loadTunnel(ctx, c, tunnelPath, &v) })
	part("routes", func() error { return s.loadRoutes(ctx, c, tunnelPath, inst, &v) })
	part("records", func() error { return loadRecords(ctx, c, inst, &v) })
	v.CheckedAt = now
	for _, r := range v.Routes {
		v.Drift = v.Drift || r.Drift
	}
	v.Drift = v.Drift || len(v.MissingRoutes) > 0

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kept == nil {
		s.kept = map[string]View{}
	}
	if len(v.Problems) == 0 {
		s.kept[inst.TunnelID] = v
	} else if kept, ok := s.kept[inst.TunnelID]; ok {
		if v.Tunnel == nil {
			v.Tunnel = kept.Tunnel
		}
		if len(v.Connections) == 0 {
			v.Connections = kept.Connections
		}
		if len(v.Routes) == 0 && len(v.MissingRoutes) == 0 {
			v.Routes, v.MissingRoutes, v.Drift = kept.Routes, kept.MissingRoutes, kept.Drift
		}
		if len(v.Records) == 0 {
			v.Records = kept.Records
		}
		v.CheckedAt = kept.CheckedAt
	}
	return v
}

func (s *Settings) Last(inst models.Installation) (View, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.kept[inst.TunnelID]
	return v, ok
}

func (s *Settings) Forget(inst models.Installation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.kept, inst.TunnelID)
}

func parseTime(value string) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil
	}
	return &t
}

func (s *Settings) loadTunnel(ctx context.Context, c cloudflare.Client, path string, v *View) error {
	var t struct {
		ID, Name, Status string
		CreatedAt        string `json:"created_at"`
		Connections      []struct {
			Colo     string `json:"colo_name"`
			Version  string `json:"client_version"`
			Origin   string `json:"origin_ip"`
			OpenedAt string `json:"opened_at"`
		}
	}
	if err := c.Get(ctx, path, nil, &t); err != nil {
		return err
	}
	v.Tunnel = &Tunnel{ID: t.ID, Name: t.Name, Status: t.Status, CreatedAt: parseTime(t.CreatedAt)}
	for _, conn := range t.Connections {
		v.Connections = append(v.Connections, Connection{Colo: strings.ToUpper(conn.Colo), Version: conn.Version, Origin: conn.Origin, Since: parseTime(conn.OpenedAt)})
	}
	return nil
}

type routeKey struct{ hostname, path, service string }

func (s *Settings) loadRoutes(ctx context.Context, c cloudflare.Client, path string, inst models.Installation, v *View) error {
	var config struct {
		Config struct {
			Ingress []dns.Rule `json:"ingress"`
		} `json:"config"`
	}
	if err := c.Get(ctx, path+"/configurations", nil, &config); err != nil {
		return err
	}
	rules, err := dns.Rules(ctx, models.New(s.DB.Read), inst.BaseDomain, s.Services)
	if err != nil {
		return err
	}
	var live, expected []routeKey
	for _, r := range config.Config.Ingress {
		live = append(live, routeKey{r.Hostname, r.Path, r.Service})
	}
	for _, r := range rules {
		expected = append(expected, routeKey{r.Hostname, r.Path, r.Service})
	}
	route := func(k routeKey, drift bool) Route {
		r := Route{Service: k.service, Drift: drift}
		if k.hostname != "" {
			r.Hostname = &k.hostname
		}
		if k.path != "" {
			r.Path = &k.path
		}
		return r
	}
	for _, k := range live {
		v.Routes = append(v.Routes, route(k, !slices.Contains(expected, k)))
	}
	for _, k := range expected {
		if !slices.Contains(live, k) {
			v.MissingRoutes = append(v.MissingRoutes, route(k, true))
		}
	}
	return nil
}

var (
	projectComment = regexp.MustCompile(`project:(\S+)`)
	houstonName    = regexp.MustCompile(`^(admin|hooks)\.`)
)

func owner(r cloudflare.Record) string {
	if m := projectComment.FindStringSubmatch(r.Comment); m != nil {
		return m[1]
	}
	if m := houstonName.FindStringSubmatch(r.Name); m != nil {
		return m[1]
	}
	if strings.HasPrefix(r.Name, "*.") {
		return "wildcard"
	}
	return "houston"
}

func loadRecords(ctx context.Context, c cloudflare.Client, inst models.Installation, v *View) error {
	var zones []cloudflare.Zone
	if err := c.Get(ctx, "/zones", url.Values{"per_page": {"50"}}, &zones); err != nil {
		return err
	}
	here := cloudflare.Target(inst.TunnelID)
	var records []Record
	for _, z := range zones {
		for n := 1; ; n++ {
			var batch []cloudflare.Record
			if err := c.Get(ctx, "/zones/"+z.ID+"/dns_records", url.Values{"per_page": {strconv.Itoa(page)}, "page": {strconv.Itoa(n)}}, &batch); err != nil {
				return err
			}
			for _, r := range batch {
				if r.IsManaged() {
					records = append(records, Record{Zone: z.Name, Name: r.Name, Project: owner(r), Proxied: r.Proxied, Here: r.Content == here})
				}
			}
			if len(batch) < page {
				break
			}
		}
	}
	slices.SortFunc(records, func(a, b Record) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	v.Records = append(v.Records, records...)
	return nil
}

type Check struct {
	OK    bool   `json:"ok"`
	Label string `json:"label"`
}

func (s *Settings) ReplaceToken(ctx context.Context, inst models.Installation, token string, now time.Time) (bool, []Check) {
	token = strings.TrimSpace(token)
	checks := []Check{}
	fail := func(label string) { checks = append(checks, Check{Label: label}) }
	pass := func(label string) { checks = append(checks, Check{OK: true, Label: label}) }
	if token == "" {
		fail("Paste the new token's value")
		return false, checks
	}
	c := cloudflare.Client{Token: token, Base: s.API}
	cfMsg := func(err error) string {
		var cf *cloudflare.Error
		if errors.As(err, &cf) {
			return cf.Msg
		}
		return err.Error()
	}

	var accounts []struct{ ID, Name string }
	if err := c.Get(ctx, "/accounts", url.Values{"per_page": {"50"}}, &accounts); err != nil {
		var cf *cloudflare.Error
		if errors.As(err, &cf) && (cf.Status == 400 || cf.Status == 401 || cf.Status == 403) {
			fail("The token isn't valid (Cloudflare: " + cf.Msg + "). Copy the token's value (not its ID), and check it's active.")
		} else {
			fail("Cloudflare: " + cfMsg(err))
		}
		return false, checks
	}
	i := slices.IndexFunc(accounts, func(a struct{ ID, Name string }) bool { return a.ID == inst.CloudflareAccountID })
	if i < 0 {
		fail("Account: the token can't see the Cloudflare account Houston uses. Make it for that account.")
		return false, checks
	}
	pass("Account · " + accounts[i].Name)

	if err := c.Get(ctx, "/accounts/"+inst.CloudflareAccountID+"/cfd_tunnel/"+inst.TunnelID, nil, nil); err != nil {
		fail("Cloudflare Tunnel: the token needs Account · Cloudflare Tunnel · Edit (Cloudflare: " + cfMsg(err) + ").")
	} else {
		pass("Cloudflare Tunnel · this server's tunnel")
	}

	domains := []string{inst.BaseDomain}
	projects, err := models.New(s.DB.Read).Projects(ctx)
	if err != nil {
		fail("Mission Control: " + err.Error())
		return false, checks
	}
	for _, p := range projects {
		if !p.CloudflareAutoConfig {
			continue
		}
		for _, d := range p.CustomDomains(inst.BaseDomain) {
			if d != inst.BaseDomain && !strings.HasSuffix(d, "."+inst.BaseDomain) && !slices.Contains(domains, d) {
				domains = append(domains, d)
			}
		}
	}
	var checked []string
	for _, domain := range domains {
		zone, err := c.ZoneOf(ctx, domain)
		if err != nil {
			fail("Zone · DNS on " + domain + ": the token needs Zone · DNS · Edit (Cloudflare: " + cfMsg(err) + ").")
			continue
		}
		if zone == nil {
			fail("Zone · DNS for " + domain + ": the token can't see its zone. Give it Zone · DNS · Edit on it (the zone must be in this account).")
			continue
		}
		if slices.Contains(checked, zone.ID) {
			continue
		}
		checked = append(checked, zone.ID)
		if err := c.Get(ctx, "/zones/"+zone.ID+"/dns_records", url.Values{"per_page": {"1"}}, nil); err != nil {
			fail("Zone · DNS on " + zone.Name + ": the token needs Zone · DNS · Edit (Cloudflare: " + cfMsg(err) + ").")
			continue
		}
		pass("Zone · DNS on " + zone.Name)
	}
	for _, check := range checks {
		if !check.OK {
			return false, checks
		}
	}
	if err := models.New(s.DB.Write).SetCloudflareToken(ctx, models.SetCloudflareTokenParams{CloudflareApiToken: crypt.Of(token), UpdatedAt: now}); err != nil {
		fail("Mission Control couldn't save it: " + err.Error())
		return false, checks
	}
	s.Forget(inst)
	return true, checks
}

type Result struct {
	Item   string  `json:"item"`
	State  string  `json:"state"`
	Reason *string `json:"reason"`
}

func result(item, state, reason string) Result {
	r := Result{Item: item, State: state}
	if reason != "" {
		r.Reason = &reason
	}
	return r
}

func (s *Settings) Repair(ctx context.Context, inst models.Installation) ([]Result, error) {
	q := models.New(s.DB.Read)
	prov := s.provider(inst)
	var results []Result
	if err := prov.PushRoutes(ctx, q, s.Services); err != nil {
		var cf *cloudflare.Error
		if !errors.As(err, &cf) {
			return nil, err
		}
		results = append(results, result("routes", "NO-GO", cf.Msg))
	} else {
		results = append(results, result("routes", "OK", ""))
	}
	perHost := inst.DnsMode == "per_host"
	if perHost {
		for _, label := range []string{"admin", "hooks"} {
			state := prov.PointServiceHost(ctx, label)
			results = append(results, result(label+"."+inst.BaseDomain, state.State, state.Reason))
		}
	}
	projects, err := q.Projects(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(projects, func(a, b models.Project) int { return strings.Compare(a.Name, b.Name) })
	for _, listed := range projects {
		itemResults, err := s.repairProject(ctx, inst, prov, listed.ID, listed.Name, perHost)
		if err != nil {
			return nil, err
		}
		results = append(results, itemResults...)
	}
	return results, nil
}

func (s *Settings) repairProject(ctx context.Context, inst models.Installation, prov dns.Provider, projectID int64, listedName string, perHost bool) ([]Result, error) {
	var (
		p      models.Project
		lease  models.DomainLease
		skip   bool
		leased bool
	)
	err := s.DB.Tx(ctx, func(tx *db.Tx) error {
		tq := models.New(tx)
		fresh, err := tq.ProjectByID(ctx, projectID)
		if errors.Is(err, sql.ErrNoRows) {
			skip = true
			return nil
		}
		if err != nil {
			return err
		}
		if deleting, err := models.Deleting(ctx, tq, fresh.ID); err != nil {
			return err
		} else if deleting {
			skip = true
			return nil
		}
		if pending, err := tq.HasPendingCopyHandover(ctx, sql.NullInt64{Int64: fresh.ID, Valid: true}); err != nil {
			return err
		} else if pending {
			skip = true
			return nil
		}
		if !fresh.CloudflareAutoConfig {
			skip = true
			return nil
		}
		served, err := tq.ProjectHasServed(ctx, fresh.ID)
		if err != nil {
			return err
		}
		if !served {
			skip = true
			return nil
		}
		l, ok, err := models.AcquireDomainLease(ctx, tq, fresh.ID, s.now())
		if err != nil {
			return err
		}
		if !ok {
			leased = true
			return nil
		}
		p, lease = fresh, l
		return nil
	})
	if err != nil {
		return nil, err
	}
	if skip {
		return nil, nil
	}
	if leased {
		return []Result{result(listedName, "BUSY", "domains are being updated; run repair again")}, nil
	}
	defer func() { _ = models.ReleaseDomainLease(s.DB, lease) }()

	var results []Result
	states := map[string]models.DomainState{}
	transient := false
	host := p.Host(inst.BaseDomain)
	if p.DefaultSubdomain && inst.BaseDomain != "" {
		if st := p.DomainStates.V[host]; st.State == models.DomainStateNotLive {
			states[host] = st
		} else if perHost {
			state := prov.PointDomain(ctx, p, host)
			results = append(results, result(host, state.State, state.Reason))
			if state.State == "CAN'T CHECK" {
				transient = true
			}
			if state.State != "DNS OK" && state.State != "DNS PENDING" && state.State != "WILDCARD" {
				states[host] = state
			}
		}
	}
	for _, domain := range p.CustomDomains(inst.BaseDomain) {
		state := prov.PointDomain(ctx, p, domain)
		states[domain] = state
		results = append(results, result(domain, state.State, state.Reason))
		if state.State == "CAN'T CHECK" {
			transient = true
		}
	}
	initialized := p.DnsInitialized || !transient
	if err := models.New(s.DB.Write).SetDomainStatesAndInitialized(ctx, models.SetDomainStatesAndInitializedParams{
		DomainStates:   models.DomainStates{V: states},
		DnsInitialized: initialized,
		UpdatedAt:      s.now(),
		ID:             p.ID,
	}); err != nil {
		return nil, err
	}
	return results, nil
}
