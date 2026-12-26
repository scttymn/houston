package cfsettings_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scttymn/gantry/crypt"
	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cfsettings"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare/cloudflaretest"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/test"
)

var services = dns.Services{MissionControl: "http://mission-control:8080", Apps: "http://kamal-proxy:80"}

func world(t *testing.T, token string) (*cfsettings.Settings, *cloudflaretest.Fake, func() models.Installation) {
	t.Helper()
	keys, _ := crypt.ParseKeys(crypt.NewKey())
	crypt.Use(keys...)
	t.Cleanup(func() { crypt.Use() })
	d := test.DB(t)
	for _, q := range []string{
		`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES
			(1, 'equip', 'web', '["web"]', '[]', '/', 80),
			(2, 'estherpictures', 'web', '["web"]', '["estherpictures.com","www.estherpictures.com"]', '/', 80),
			(3, 'fresh', 'web', '["web"]', '[]', '/', 80)`,
		`INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at) VALUES (1, 1, 'go', 'a', 'main', CURRENT_TIMESTAMP), (2, 1, 'go', 'a', 'main', CURRENT_TIMESTAMP)`,
	} {
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := d.Write.Exec(`INSERT INTO installations (id, base_domain, dns_mode, cloudflare_zone_id, cloudflare_account_id, tunnel_id, cloudflare_api_token, cloudflare_connected_at)
		VALUES (1, 'svnmns.com', 'per_host', 'zbase', 'acct', 'tun', ?, CURRENT_TIMESTAMP)`, crypt.Of(token)); err != nil {
		t.Fatal(err)
	}
	fake := cloudflaretest.New(t)
	fake.Zone("zbase", "svnmns.com", "active")
	fake.Zone("zeq", "estherpictures.com", "active")
	fake.Account("acct", "Seven Moons")
	fake.TunnelDetails("acct", "tun", map[string]any{"id": "tun", "name": "houston-svnmns", "status": "healthy", "created_at": "2026-09-01T10:00:00Z",
		"connections": []map[string]any{{"colo_name": "mci01", "client_version": "2026.9.1", "origin_ip": "99.98.226.252", "opened_at": "2026-09-24T20:10:01Z"},
			{"colo_name": "dfw08", "client_version": "2026.9.1", "origin_ip": "99.98.226.252", "opened_at": "2026-09-24T20:10:02Z"}}})
	rules, _ := dns.Rules(context.Background(), models.New(d.Read), "svnmns.com", services)
	config, _ := json.Marshal(map[string]any{"config": map[string]any{"ingress": rules}})
	fake.Configure("acct", "tun", string(config))
	inst := func() models.Installation {
		i, err := models.New(d.Read).CurrentInstallation(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return i
	}
	return &cfsettings.Settings{DB: d, API: fake.URL, Services: services}, fake, inst
}

func TestViewTunnel(t *testing.T) {
	s, _, inst := world(t, "cf-token")
	v := s.Fetch(context.Background(), inst(), time.Now())
	if v.Tunnel == nil || v.Tunnel.Name != "houston-svnmns" || v.Tunnel.ID != "tun" || v.Tunnel.Status != "healthy" || len(v.Problems) != 0 {
		t.Fatalf("view %+v", v)
	}
	c := v.Connections[0]
	if len(v.Connections) != 2 || c.Colo != "MCI01" || c.Version != "2026.9.1" || c.Origin != "99.98.226.252" || !c.Since.Equal(time.Date(2026, 9, 24, 20, 10, 1, 0, time.UTC)) {
		t.Errorf("connections %+v", v.Connections)
	}
}

func TestViewRoutes(t *testing.T) {
	s, fake, inst := world(t, "cf-token")
	v := s.Fetch(context.Background(), inst(), time.Now())
	var hosts []string
	for _, r := range v.Routes {
		if r.Hostname == nil {
			hosts = append(hosts, "-")
		} else {
			hosts = append(hosts, *r.Hostname)
		}
	}
	if strings.Join(hosts, " ") != "admin.svnmns.com hooks.svnmns.com hooks.svnmns.com -" || v.Drift || len(v.MissingRoutes) != 0 {
		t.Errorf("routes %q, drift %v", hosts, v.Drift)
	}
	b, _ := json.Marshal(v.Routes[1])
	if string(b) != `{"hostname":"hooks.svnmns.com","path":"^/[a-z0-9-]+$","service":"http://mission-control:8080","drift":false}` {
		t.Errorf("route %s", b)
	}
	fake.Configure("acct", "tun", `{"config":{"ingress":[{"hostname":"admin.svnmns.com","service":"http://elsewhere:80"},
		{"hostname":"hooks.svnmns.com","path":"^/[a-z0-9-]+$","service":"http://mission-control:8080"},
		{"hostname":"hooks.svnmns.com","service":"http_status:404"},{"service":"http://kamal-proxy:80"}]}}`)
	v = s.Fetch(context.Background(), inst(), time.Now())
	if !v.Drift || !v.Routes[0].Drift || v.Routes[1].Drift || len(v.MissingRoutes) != 1 || *v.MissingRoutes[0].Hostname != "admin.svnmns.com" {
		t.Errorf("drift %+v %+v", v.Routes, v.MissingRoutes)
	}
	fake.Configure("acct", "tun", `{"config":{"ingress":[{"hostname":"hooks.svnmns.com","path":"^/[a-z0-9-]+$","service":"http://mission-control:8080"},
		{"hostname":"hooks.svnmns.com","service":"http_status:404"},{"service":"http://kamal-proxy:80"}]}}`)
	if v = s.Fetch(context.Background(), inst(), time.Now()); !v.Drift || len(v.MissingRoutes) != 1 {
		t.Errorf("missing only: %+v", v)
	}
}

func TestViewRecords(t *testing.T) {
	s, fake, inst := world(t, "cf-token")
	here := "tun.cfargotunnel.com"
	fake.Record("zbase", cloudflare.Record{Name: "admin.svnmns.com", Comment: "managed-by:houston", Content: here, Proxied: true})
	fake.Record("zbase", cloudflare.Record{Name: "equip.svnmns.com", Comment: "managed-by:houston project:equip", Content: here, Proxied: true})
	fake.Record("zbase", cloudflare.Record{Name: "other.svnmns.com", Comment: "managed-by:houston project:other", Content: "ffff0000-second-box.cfargotunnel.com"})
	fake.Record("zbase", cloudflare.Record{Name: "git.svnmns.com", Content: "192.0.2.1"})
	fake.Record("zbase", cloudflare.Record{Name: "*.svnmns.com", Comment: "managed-by:houston", Content: here})
	fake.Record("zeq", cloudflare.Record{Name: "estherpictures.com", Comment: "managed-by:houston project:estherpictures", Content: here})
	v := s.Fetch(context.Background(), inst(), time.Now())
	b, _ := json.Marshal(v.Records)
	want := `[{"zone":"estherpictures.com","name":"estherpictures.com","project":"estherpictures","proxied":false,"here":true},` +
		`{"zone":"svnmns.com","name":"*.svnmns.com","project":"wildcard","proxied":false,"here":true},` +
		`{"zone":"svnmns.com","name":"admin.svnmns.com","project":"admin","proxied":true,"here":true},` +
		`{"zone":"svnmns.com","name":"equip.svnmns.com","project":"equip","proxied":true,"here":true},` +
		`{"zone":"svnmns.com","name":"other.svnmns.com","project":"other","proxied":false,"here":false}]`
	if string(b) != want {
		t.Errorf("= %s", b)
	}
}

func TestViewProblems(t *testing.T) {
	s, fake, inst := world(t, "cf-token")
	if _, ok := s.Last(inst()); ok {
		t.Fatal("a view before any")
	}
	fake.Record("zbase", cloudflare.Record{Name: "equip.svnmns.com", Comment: "managed-by:houston project:equip"})
	now := time.Now()
	s.Fetch(context.Background(), inst(), now)
	kept, ok := s.Last(inst())
	if !ok || kept.CheckedAt != now || kept.Stale(now.Add(time.Minute)) || !kept.Stale(now.Add(cfsettings.StaleAfter+time.Second)) {
		t.Errorf("kept %+v", kept)
	}

	fake.FailCall("GET /accounts/acct/cfd_tunnel/tun", "Authentication error")
	fake.FailCall("GET /accounts/acct/cfd_tunnel/tun/configurations", "couldn't reach Cloudflare")
	fake.FailCall("GET /zones", "timed out")
	failed := s.Fetch(context.Background(), inst(), now.Add(time.Minute))
	if strings.Join(failed.Problems, "\n") != "tunnel: Authentication error\nroutes: couldn't reach Cloudflare\nrecords: timed out" {
		t.Errorf("problems %q", failed.Problems)
	}
	if failed.Tunnel == nil || failed.Tunnel.Name != "houston-svnmns" || len(failed.Routes) != 4 || len(failed.Records) != 1 || failed.CheckedAt != now {
		t.Errorf("what failed isn't shown from the last: %+v", failed)
	}
	if kept, _ := s.Last(inst()); kept.CheckedAt != now {
		t.Errorf("replaced: %+v", kept)
	}

	s2 := &cfsettings.Settings{DB: s.DB, API: s.API, Services: services}
	if v := s2.Fetch(context.Background(), inst(), now); v.Tunnel != nil || len(v.Routes) != 0 || len(v.Problems) != 3 {
		t.Errorf("= %+v", v)
	}
	s.DB.Write.Exec(`UPDATE installations SET tunnel_id = 'another'`)
	if _, ok := s.Last(inst()); ok {
		t.Error("another tunnel's view")
	}
}

func TestReplaceToken(t *testing.T) {
	s, _, inst := world(t, "cf-token")
	if s.Fetch(context.Background(), inst(), time.Now()); len(s.Fetch(context.Background(), inst(), time.Now()).Problems) != 0 {
		t.Fatal("no view kept")
	}
	s.DB.Write.Exec(`UPDATE installations SET cloudflare_api_token = ?`, crypt.Of("old-token"))
	replaced, checks := s.ReplaceToken(context.Background(), inst(), " cf-token ", time.Now())
	b, _ := json.Marshal(checks)
	if !replaced || string(b) != `[{"ok":true,"label":"Account · Seven Moons"},{"ok":true,"label":"Cloudflare Tunnel · this server's tunnel"},`+
		`{"ok":true,"label":"Zone · DNS on svnmns.com"},{"ok":true,"label":"Zone · DNS on estherpictures.com"}]` {
		t.Errorf("= %v %s", replaced, b)
	}
	if got := inst().CloudflareApiToken.Reveal(); got != "cf-token" {
		t.Errorf("token %q", got)
	}
	var raw string
	s.DB.Read.QueryRow(`SELECT cloudflare_api_token FROM installations`).Scan(&raw)
	if strings.Contains(raw, "cf-token") {
		t.Error("stored in the clear")
	}
	if _, ok := s.Last(inst()); ok {
		t.Error("the old token's view is kept")
	}
}

func TestReplaceTokenRefused(t *testing.T) {
	for _, c := range []struct {
		name, token, want string
		arrange           func(s *cfsettings.Settings, fake *cloudflaretest.Fake)
	}{
		{"blank", "  ", "Paste the new token's value", nil},
		{"rejected", "wrong", "The token isn't valid (Cloudflare: Invalid API Token). Copy the token's value (not its ID), and check it's active.", nil},
		{"another account", "cf-token", "Account: the token can't see the Cloudflare account Houston uses. Make it for that account.",
			func(s *cfsettings.Settings, _ *cloudflaretest.Fake) {
				s.DB.Write.Exec(`UPDATE installations SET cloudflare_account_id = 'theirs'`)
			}},
		{"no tunnel access", "cf-token", "Cloudflare Tunnel: the token needs Account · Cloudflare Tunnel · Edit (Cloudflare: Authentication error).",
			func(_ *cfsettings.Settings, fake *cloudflaretest.Fake) {
				fake.FailCall("GET /accounts/acct/cfd_tunnel/tun", "Authentication error")
			}},
		{"no DNS on the base zone", "cf-token", "Zone · DNS on svnmns.com: the token needs Zone · DNS · Edit (Cloudflare: Authentication error).",
			func(_ *cfsettings.Settings, fake *cloudflaretest.Fake) {
				fake.FailCall("GET /zones/zbase/dns_records", "Authentication error")
			}},
		{"no DNS on a project domain's zone", "cf-token", "Zone · DNS on estherpictures.com: the token needs Zone · DNS · Edit (Cloudflare: Authentication error).",
			func(_ *cfsettings.Settings, fake *cloudflaretest.Fake) {
				fake.FailCall("GET /zones/zeq/dns_records", "Authentication error")
			}},
		{"a domain's zone it can't see", "cf-token", "Zone · DNS for shop.example.com: the token can't see its zone. Give it Zone · DNS · Edit on it (the zone must be in this account).",
			func(s *cfsettings.Settings, _ *cloudflaretest.Fake) {
				s.DB.Write.Exec(`UPDATE projects SET domains = '["shop.example.com"]' WHERE id = 3`)
			}},
	} {
		s, fake, inst := world(t, "old-token")
		if c.arrange != nil {
			c.arrange(s, fake)
		}
		replaced, checks := s.ReplaceToken(context.Background(), inst(), c.token, time.Now())
		var failed []string
		for _, check := range checks {
			if !check.OK {
				failed = append(failed, check.Label)
			}
		}
		if replaced || strings.Join(failed, " | ") != c.want {
			t.Errorf("%s: = %v %q", c.name, replaced, failed)
		}
		if got := inst().CloudflareApiToken.Reveal(); got != "old-token" {
			t.Errorf("%s: the token is %q", c.name, got)
		}
	}
}

func TestRepair(t *testing.T) {
	s, fake, inst := world(t, "cf-token")
	fake.Configure("acct", "tun", `{}`)
	fake.Record("zbase", cloudflare.Record{Name: "admin.svnmns.com", Comment: "managed-by:houston", Content: "old.cfargotunnel.com"})
	fake.Record("zbase", cloudflare.Record{Name: "equip.svnmns.com", Comment: "managed-by:houston project:equip", Content: "old.cfargotunnel.com"})
	fake.Record("zbase", cloudflare.Record{Name: "hooks.svnmns.com", Content: "somewhere-else"})
	results, err := s.Repair(context.Background(), inst())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(results)
	want := `[{"item":"routes","state":"OK","reason":null},{"item":"admin.svnmns.com","state":"DNS OK","reason":null},` +
		`{"item":"hooks.svnmns.com","state":"NO-GO","reason":"hooks.svnmns.com has a record Houston didn't create; remove it in Cloudflare, then repair again"},` +
		`{"item":"equip.svnmns.com","state":"DNS OK","reason":null},{"item":"estherpictures.svnmns.com","state":"DNS OK","reason":null},` +
		`{"item":"estherpictures.com","state":"DNS OK","reason":null},{"item":"www.estherpictures.com","state":"DNS OK","reason":null}]`
	if string(b) != want {
		t.Errorf("= %s", b)
	}
	if !strings.Contains(fake.Tunnel("acct", "tun"), `"hostname":"admin.svnmns.com"`) {
		t.Errorf("routes %s", fake.Tunnel("acct", "tun"))
	}
	for _, r := range fake.Records("zbase") {
		switch r.Name {
		case "hooks.svnmns.com":
			if r.Content != "somewhere-else" {
				t.Errorf("the foreign record was touched: %+v", r)
			}
		case "admin.svnmns.com", "equip.svnmns.com", "estherpictures.svnmns.com":
			if r.Content != "tun.cfargotunnel.com" {
				t.Errorf("not pointed: %+v", r)
			}
		case "fresh.svnmns.com":
			t.Error("never deployed: pointed at its first GO")
		}
	}
	var states string
	s.DB.Read.QueryRow(`SELECT domain_states FROM projects WHERE id = 2`).Scan(&states)
	if states != `{"estherpictures.com":{"state":"DNS OK","reason":null},"www.estherpictures.com":{"state":"DNS OK","reason":null}}` {
		t.Errorf("states %s", states)
	}

	fake.FailCall("PUT /accounts/acct/cfd_tunnel/tun/configurations", "Authentication error")
	results, _ = s.Repair(context.Background(), inst())
	if results[0].State != "NO-GO" || *results[0].Reason != "Authentication error" {
		t.Errorf("routes %+v", results[0])
	}
}

func TestViewRecordPages(t *testing.T) {
	s, fake, inst := world(t, "cf-token")
	for i := range 101 {
		fake.Record("zbase", cloudflare.Record{Name: "p" + strconv.Itoa(i) + ".svnmns.com", Comment: "managed-by:houston project:p"})
	}
	if v := s.Fetch(context.Background(), inst(), time.Now()); len(v.Records) != 101 {
		t.Errorf("%d records", len(v.Records))
	}
}

func TestRepairOwnName(t *testing.T) {
	s, _, inst := world(t, "cf-token")
	s.DB.Write.Exec(`UPDATE projects SET domains = '["equip.svnmns.com"]' WHERE id = 1`)
	results, err := s.Repair(context.Background(), inst())
	n := 0
	for _, r := range results {
		if r.Item == "equip.svnmns.com" {
			n++
		}
	}
	var states string
	s.DB.Read.QueryRow(`SELECT domain_states FROM projects WHERE id = 1`).Scan(&states)
	if err != nil || n != 1 || states != "{}" {
		t.Errorf("%d results, states %s, %v", n, states, err)
	}
}

func TestReplaceTokenAndRepairRespectDomainSettings(t *testing.T) {
	s, fake, inst := world(t, "cf-token")
	s.DB.Write.Exec(`UPDATE projects SET cloudflare_auto_config = 0, domain_states = '{"estherpictures.com":{"state":"MANUAL","reason":"custom"}}' WHERE id = 2`)
	s.DB.Write.Exec(`UPDATE projects SET domains = '["unmanaged.org"]', cloudflare_auto_config = 0 WHERE id = 3`)

	replaced, checks := s.ReplaceToken(context.Background(), inst(), "cf-token", time.Now())
	if !replaced {
		t.Fatalf("ReplaceToken failed on unmanaged zones: %+v", checks)
	}
	for _, c := range checks {
		if strings.Contains(c.Label, "estherpictures.com") || strings.Contains(c.Label, "unmanaged.org") {
			t.Errorf("ReplaceToken checked zone for project with auto-config off: %+v", c)
		}
	}

	s.DB.Write.Exec(`UPDATE projects SET default_subdomain = 0, domains = '["custom.svnmns.com"]' WHERE id = 1`)
	results, err := s.Repair(context.Background(), inst())
	if err != nil {
		t.Fatal(err)
	}
	var items []string
	for _, r := range results {
		items = append(items, r.Item)
	}
	if strings.Contains(strings.Join(items, " "), "equip.svnmns.com") {
		t.Errorf("Repair pointed disabled default_subdomain: %v", items)
	}
	if !strings.Contains(strings.Join(items, " "), "custom.svnmns.com") {
		t.Errorf("Repair missed custom domain: %v", items)
	}
	if strings.Contains(strings.Join(items, " "), "estherpictures") {
		t.Errorf("Repair touched project with auto-config off: %v", items)
	}
	if got := fake.Records("zeq"); len(got) != 0 {
		t.Errorf("Repair wrote DNS records for project with auto-config off: %+v", got)
	}
	var states string
	s.DB.Read.QueryRow(`SELECT domain_states FROM projects WHERE id = 2`).Scan(&states)
	if states != `{"estherpictures.com":{"state":"MANUAL","reason":"custom"}}` {
		t.Errorf("Repair overwrote domain_states for auto-config off project: %s", states)
	}
}

func TestRepairRecordsDefaultSubdomainFailure(t *testing.T) {
	s, fake, inst := world(t, "cf-token")
	fake.Record("zbase", cloudflare.Record{Name: "equip.svnmns.com", Content: "192.0.2.9"})
	if _, err := s.Repair(context.Background(), inst()); err != nil {
		t.Fatal(err)
	}
	var equipStates, estherStates string
	s.DB.Read.QueryRow(`SELECT domain_states FROM projects WHERE id = 1`).Scan(&equipStates)
	s.DB.Read.QueryRow(`SELECT domain_states FROM projects WHERE id = 2`).Scan(&estherStates)
	if !strings.Contains(equipStates, `"equip.svnmns.com":{"state":"NO-GO"`) {
		t.Errorf("equip states = %s, want NO-GO for equip.svnmns.com", equipStates)
	}
	if strings.Contains(estherStates, `"estherpictures.svnmns.com"`) {
		t.Errorf("esther states = %s, want OK default subdomain omitted", estherStates)
	}
}

func TestRepairReloadsProjectUnderLeaseAndSkipsLeased(t *testing.T) {
	ctx := context.Background()
	s, fake, inst := world(t, "cf-token")
	now := time.Now().UTC().Truncate(time.Second)

	var lease models.DomainLease
	if err := s.DB.Tx(ctx, func(tx *db.Tx) error {
		var ok bool
		var err error
		lease, ok, err = models.AcquireDomainLease(ctx, models.New(tx), 1, now)
		if err != nil || !ok {
			t.Fatalf("acquire = %v, %v", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.DB.Write.Exec(`UPDATE projects SET domain_states = '{"keep.example.com":{"state":"DNS OK"}}' WHERE id = 1`)

	s.Now = func() time.Time { return now.Add(time.Second) }
	results, err := s.Repair(ctx, inst())
	if err != nil {
		t.Fatal(err)
	}
	var equipState, estherSeen bool
	for _, r := range results {
		if r.Item == "equip" && r.State == "BUSY" {
			equipState = true
		}
		if r.Item == "equip.svnmns.com" {
			t.Errorf("Repair pointed leased project's host: %+v", r)
		}
		if r.Item == "estherpictures.com" {
			estherSeen = true
		}
	}
	if !equipState || !estherSeen {
		t.Errorf("results = %+v, want equip BUSY and estherpictures repaired", results)
	}
	var states string
	s.DB.Read.QueryRow(`SELECT domain_states FROM projects WHERE id = 1`).Scan(&states)
	if states != `{"keep.example.com":{"state":"DNS OK"}}` {
		t.Errorf("Repair overwrote leased project's domain_states: %s", states)
	}
	for _, r := range fake.Records("zbase") {
		if r.Name == "equip.svnmns.com" {
			t.Errorf("Repair wrote DNS for leased project: %+v", r)
		}
	}
	_ = models.ReleaseDomainLease(s.DB, lease)
}

type fakeRepairProvider struct {
	pushed       int
	serviceHosts []string
	pointed      []string
	onPoint      func(project, domain string)
}

func (f *fakeRepairProvider) Configured() bool            { return true }
func (f *fakeRepairProvider) Check(context.Context) error { return nil }
func (f *fakeRepairProvider) PointDomain(_ context.Context, p models.Project, domain string) models.DomainState {
	f.pointed = append(f.pointed, p.Name+":"+domain)
	if f.onPoint != nil {
		f.onPoint(p.Name, domain)
	}
	return models.DomainState{State: "DNS OK"}
}
func (f *fakeRepairProvider) EnsureDomain(ctx context.Context, p models.Project, domain string) dns.PointResult {
	return dns.PointResult{State: f.PointDomain(ctx, p, domain)}
}
func (f *fakeRepairProvider) RemoveDomain(context.Context, models.Project, string) (dns.RemoveResult, error) {
	return dns.RemoveResult{}, nil
}
func (f *fakeRepairProvider) RestoreDomain(context.Context, models.Project, string, cloudflare.Record) error {
	return nil
}
func (f *fakeRepairProvider) TransferDomain(context.Context, string, string, string) (dns.TransferResult, error) {
	return dns.TransferResult{}, nil
}
func (f *fakeRepairProvider) RemoveProjectRecords(context.Context, *models.Queries, models.Project) ([]dns.RemovalEvent, error) {
	return nil, nil
}
func (f *fakeRepairProvider) PointServiceHost(_ context.Context, label string) models.DomainState {
	f.serviceHosts = append(f.serviceHosts, label)
	return models.DomainState{State: "DNS OK"}
}
func (f *fakeRepairProvider) PushRoutes(context.Context, *models.Queries, dns.Services) error {
	f.pushed++
	return nil
}

func TestRepairUsesCustomDNSProviderAndReloadsChangedProject(t *testing.T) {
	ctx := context.Background()
	s, fake, inst := world(t, "cf-token")
	prov := &fakeRepairProvider{
		onPoint: func(project, _ string) {
			if project == "equip" {
				s.DB.Write.Exec(`UPDATE projects SET domains = '["estherpictures.com"]' WHERE id = 2`)
			}
		},
	}
	s.Provider = func(models.Installation) dns.Provider { return prov }
	fake.Fail("should not hit raw cloudflare")

	if _, err := s.Repair(ctx, inst()); err != nil {
		t.Fatal(err)
	}
	if prov.pushed != 1 || strings.Join(prov.serviceHosts, ",") != "admin,hooks" {
		t.Errorf("provider calls pushed=%d serviceHosts=%v", prov.pushed, prov.serviceHosts)
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("Repair bypassed Provider: %v", fake.Calls())
	}
	if strings.Contains(strings.Join(prov.pointed, ","), "www.estherpictures.com") {
		t.Errorf("Repair did not reload project 2 under lease; pointed=%v", prov.pointed)
	}
	var states string
	s.DB.Read.QueryRow(`SELECT domain_states FROM projects WHERE id = 2`).Scan(&states)
	if strings.Contains(states, "www.estherpictures.com") {
		t.Errorf("Repair wrote stale domain_states: %s", states)
	}
}

func TestRepairSkipsCopyBeforeHandover(t *testing.T) {
	ctx := context.Background()
	s, _, inst := world(t, "cf-token")
	if _, err := s.DB.Write.Exec(`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES (99, 'store', 'web', '["web"]', '["estherpictures.com"]', '{}', '/up', 3000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Write.Exec(`INSERT INTO deploys (id, project_id, number, kind, status, sha, ref, heartbeat_at, switched_at) VALUES (99, 99, 1, 'copy', 'in_flight', 'bbb', 'main', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Write.Exec(`INSERT INTO project_copies (id, project_id, from_project_id, deploy_id, from_name, to_name, sha, requested_by, status) VALUES (1, 99, 2, 99, 'esther', 'store', 'bbb', 'admin', 'running')`); err != nil {
		t.Fatal(err)
	}
	prov := &fakeRepairProvider{}
	s.Provider = func(models.Installation) dns.Provider { return prov }

	if _, err := s.Repair(ctx, inst()); err != nil {
		t.Fatal(err)
	}
	for _, call := range prov.pointed {
		if strings.HasPrefix(call, "store:") {
			t.Errorf("Repair pointed pre-handover copy domain: %s", call)
		}
	}
}

func TestRepairReadsClockPerProjectLease(t *testing.T) {
	ctx := context.Background()
	s, _, inst := world(t, "cf-token")
	cur := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	s.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	var estherExpiry time.Time
	prov := &fakeRepairProvider{
		onPoint: func(project, _ string) {
			if project == "equip" {
				mu.Lock()
				cur = cur.Add(3 * time.Minute)
				mu.Unlock()
				return
			}
			if project == "estherpictures" && estherExpiry.IsZero() {
				var exp sql.NullTime
				s.DB.Read.QueryRow(`SELECT domain_lease_expires_at FROM projects WHERE id = 2`).Scan(&exp)
				estherExpiry = exp.Time
			}
		},
	}
	s.Provider = func(models.Installation) dns.Provider { return prov }

	if _, err := s.Repair(ctx, inst()); err != nil {
		t.Fatal(err)
	}
	wantExpiry := time.Date(2026, 12, 26, 12, 3, 0, 0, time.UTC).Add(models.DomainLeaseTTL)
	if !estherExpiry.Equal(wantExpiry) {
		t.Errorf("esther lease expiry = %v, want %v (fresh clock read when acquiring second project's lease)", estherExpiry, wantExpiry)
	}
}

func TestRepairSkipsNotLiveDefaultSubdomain(t *testing.T) {
	ctx := context.Background()
	s, _, inst := world(t, "cf-token")
	if _, err := s.DB.Write.Exec(`UPDATE projects SET domains = '[]', default_subdomain = 1, domain_states = '{"equip.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	prov := &fakeRepairProvider{}
	s.Provider = func(models.Installation) dns.Provider { return prov }

	if _, err := s.Repair(ctx, inst()); err != nil {
		t.Fatal(err)
	}
	for _, call := range prov.pointed {
		if call == "equip:equip.svnmns.com" {
			t.Errorf("Repair pointed NOT LIVE default subdomain: %v", prov.pointed)
		}
	}
	p, _ := models.New(s.DB.Read).ProjectByID(ctx, 1)
	if st := p.DomainStates.V["equip.svnmns.com"]; st.State != "NOT LIVE" {
		t.Errorf("Repair cleared NOT LIVE state: %+v", p.DomainStates.V)
	}
}
