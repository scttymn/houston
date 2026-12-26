package domains_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scttymn/gantry/crypt"
	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/live"
	"github.com/scttymn/gantry/sign"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare/cloudflaretest"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd/dockercmdtest"
	"github.com/scttymn/houston/mission_control/app/services/domains"
	"github.com/scttymn/houston/mission_control/test"
)

type recorder struct {
	mu           sync.Mutex
	events       []string
	configured   bool
	ensure       map[string]dns.PointResult
	removeErr    map[string]error
	removePrev   map[string]*cloudflare.Record
	pushErr      error
	pushFailAt   int
	pushCalls    int
	onEnsure     func(domain string)
	removed      []string
	restored     []cloudflare.Record
	ensured      []string
	routePushes  int
	seenCtxErrs  []error
	pushSawHosts [][]string
}

func (r *recorder) record(ev string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *recorder) Configured() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.configured
}

func (r *recorder) Check(context.Context) error { return nil }

func (r *recorder) PointDomain(ctx context.Context, p models.Project, domain string) models.DomainState {
	return r.EnsureDomain(ctx, p, domain).State
}

func (r *recorder) EnsureDomain(ctx context.Context, _ models.Project, domain string) dns.PointResult {
	r.mu.Lock()
	r.seenCtxErrs = append(r.seenCtxErrs, ctx.Err())
	r.events = append(r.events, "ensure:"+domain)
	r.ensured = append(r.ensured, domain)
	res, ok := r.ensure[domain]
	cb := r.onEnsure
	r.mu.Unlock()
	if cb != nil {
		cb(domain)
	}
	if !ok {
		return dns.PointResult{State: models.DomainState{State: "DNS OK"}, Action: dns.PointCreated}
	}
	return res
}

func (r *recorder) RemoveDomain(ctx context.Context, p models.Project, domain string) (dns.RemoveResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seenCtxErrs = append(r.seenCtxErrs, ctx.Err())
	r.events = append(r.events, "remove:"+domain)
	r.removed = append(r.removed, domain)
	prev, hasPrev := r.removePrev[domain]
	if !hasPrev {
		prev = &cloudflare.Record{Type: "CNAME", Name: domain, Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:" + p.Name}
	}
	if err, ok := r.removeErr[domain]; ok {
		return dns.RemoveResult{Previous: prev}, err
	}
	return dns.RemoveResult{Previous: prev}, nil
}

func (r *recorder) RestoreDomain(ctx context.Context, _ models.Project, domain string, previous cloudflare.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seenCtxErrs = append(r.seenCtxErrs, ctx.Err())
	r.events = append(r.events, "restore:"+domain)
	r.restored = append(r.restored, previous)
	return nil
}

func (r *recorder) TransferDomain(context.Context, string, string, string) (dns.TransferResult, error) {
	return dns.TransferResult{}, nil
}

func (r *recorder) RemoveProjectRecords(context.Context, *models.Queries, models.Project) ([]dns.RemovalEvent, error) {
	return nil, nil
}

func (r *recorder) PointServiceHost(context.Context, string) models.DomainState {
	return models.DomainState{State: "DNS OK"}
}

func (r *recorder) PushRoutes(ctx context.Context, q *models.Queries, _ dns.Services) error {
	r.mu.Lock()
	r.seenCtxErrs = append(r.seenCtxErrs, ctx.Err())
	r.pushCalls++
	r.routePushes++
	r.events = append(r.events, "push_routes")
	if q != nil {
		if ps, err := q.ProjectsInMaintenance(ctx); err == nil {
			var hosts []string
			for _, p := range ps {
				hosts = append(hosts, p.Hostnames("svnmns.com")...)
			}
			r.pushSawHosts = append(r.pushSawHosts, hosts)
		}
	}
	failAt := r.pushFailAt
	calls := r.pushCalls
	pushErr := r.pushErr
	r.mu.Unlock()
	if failAt > 0 && calls == failAt {
		return pushErr
	}
	if failAt == 0 {
		return pushErr
	}
	return nil
}

type tracingDocker struct {
	mu          sync.Mutex
	events      *recorder
	state       string
	catErr      bool
	setErr      func(hosts []string) error
	calls       [][]string
	onHosts     func(hosts []string)
	seenCtxErrs []error
}

func (d *tracingDocker) Run(ctx context.Context, args []string, _ dockercmd.Opts) dockercmd.Result {
	d.mu.Lock()
	d.seenCtxErrs = append(d.seenCtxErrs, ctx.Err())
	d.calls = append(d.calls, slices.Clone(args))
	isCat := len(args) >= 3 && args[0] == "exec" && args[1] == "kamal-proxy" && args[2] == "cat"
	isDeploy := len(args) >= 4 && args[0] == "exec" && args[1] == "kamal-proxy" && args[2] == "kamal-proxy" && args[3] == "deploy"
	state := d.state
	catErr := d.catErr
	setErr := d.setErr
	onHosts := d.onHosts
	d.mu.Unlock()

	if isCat {
		if d.events != nil {
			d.events.record("docker:cat")
		}
		if catErr {
			return dockercmdtest.Fail(1, "container stopped")
		}
		return dockercmdtest.OK(state)
	}
	if isDeploy {
		var hosts []string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--host" {
				hosts = append(hosts, args[i+1])
			}
		}
		if d.events != nil {
			d.events.record("docker:deploy:" + strings.Join(hosts, ","))
		}
		if onHosts != nil {
			onHosts(hosts)
		}
		if setErr != nil {
			if err := setErr(hosts); err != nil {
				return dockercmdtest.Fail(1, err.Error())
			}
		}
		return dockercmdtest.OK("")
	}
	return dockercmdtest.OK("")
}

func (d *tracingDocker) Pipe(context.Context, []string, []string, dockercmd.Opts) dockercmd.Result {
	return dockercmdtest.OK("")
}

func proxyStateJSON(entries map[string][]string) string {
	var raw []map[string]any
	for name, hosts := range entries {
		raw = append(raw, map[string]any{
			"name":           name,
			"options":        map[string]any{"hosts": hosts},
			"active_targets": []string{"abc:3000"},
			"target_options": map[string]any{
				"health_check_config": map[string]any{"path": "/up", "interval": 1_000_000_000, "timeout": 5_000_000_000},
				"response_timeout":    30_000_000_000,
			},
		})
	}
	b, _ := json.Marshal(raw)
	return string(b)
}

type world struct {
	t      *testing.T
	db     *db.DB
	prov   *recorder
	docker *tracingDocker
	hub    *live.Hub
	mgr    domains.Manager
}

func newWorld(t *testing.T, dnsMode string) *world {
	t.Helper()
	d := test.DB(t)
	must := func(q string, args ...any) {
		if _, err := d.Write.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO installations (id, base_domain, dns_mode, tunnel_id, cloudflare_connected_at) VALUES (1, 'svnmns.com', ?, 'tun', CURRENT_TIMESTAMP)`, dnsMode)
	must(`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES (1, 'shop', 'web', '["web"]', '[]', '{}', '/up', 3000)`)
	prov := &recorder{configured: true, ensure: map[string]dns.PointResult{}, removeErr: map[string]error{}, removePrev: map[string]*cloudflare.Record{}}
	docker := &tracingDocker{events: prov, state: proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com"}})}
	hub := live.New(sign.Signer{Key: []byte("test-signing-key-0123456789abcdef")}, live.Options{})
	mgr := domains.Manager{
		DB:       d,
		Docker:   docker,
		Services: dns.Services{MissionControl: "http://mc:8080", Apps: "http://proxy:80"},
		Provider: func(models.Installation) dns.Provider { return prov },
		Live:     hub,
		Board:    "flight_board",
	}
	return &world{t: t, db: d, prov: prov, docker: docker, hub: hub, mgr: mgr}
}

func (w *world) exec(q string, args ...any) {
	w.t.Helper()
	if _, err := w.db.Write.Exec(q, args...); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
}

func (w *world) markServed(projectID int64) {
	w.exec(`INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at) VALUES (?, 1, 'go', 'aaa', 'refs/heads/main', CURRENT_TIMESTAMP)`, projectID)
}

func (w *world) project(id int64) models.Project {
	w.t.Helper()
	p, err := models.New(w.db.Read).ProjectByID(context.Background(), id)
	if err != nil {
		w.t.Fatal(err)
	}
	return p
}

func (w *world) inst() models.Installation {
	w.t.Helper()
	i, err := models.New(w.db.Read).CurrentInstallation(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return i
}

func TestSummary(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "tunnel")
	w.exec(`UPDATE projects SET domains = '["shop.example.com"]', domain_states = '{"shop.example.com":{"state":"DNS OK","reason":null}}' WHERE id = 1`)
	w.markServed(1)

	got, err := w.mgr.Summary(ctx, w.inst(), w.project(1))
	if err != nil {
		t.Fatal(err)
	}
	if !got.DefaultSubdomain || got.DefaultHost != "shop.svnmns.com" || !got.CloudflareAutoConfig || !got.CloudflareConnected ||
		!slices.Equal(got.Hosts, []string{"shop.svnmns.com", "shop.example.com"}) || len(got.Domains) != 2 ||
		got.Domains[0].Host != "shop.svnmns.com" || !got.Domains[0].Default || got.Domains[0].State != "WILDCARD" || got.Domains[0].Reason != nil ||
		got.Domains[1].Host != "shop.example.com" || got.Domains[1].Default || got.Domains[1].State != "DNS OK" {
		t.Errorf("wildcard served summary = %+v", got)
	}

	w2 := newWorld(t, "per_host")
	w2.exec(`UPDATE projects SET domains = '["shop.example.com"]' WHERE id = 1`)
	got2, err := w2.mgr.Summary(ctx, w2.inst(), w2.project(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(got2.Domains) != 2 || got2.Domains[0].State != "AFTER FIRST GO" || got2.Domains[1].State != "AFTER FIRST GO" {
		t.Errorf("unserved per_host summary = %+v", got2)
	}

	w2.exec(`UPDATE projects SET cloudflare_auto_config = 0, default_subdomain = 0 WHERE id = 1`)
	w2.prov.configured = false
	got3, err := w2.mgr.Summary(ctx, w2.inst(), w2.project(1))
	if err != nil {
		t.Fatal(err)
	}
	if got3.DefaultSubdomain || got3.DefaultHost != "shop.svnmns.com" || got3.CloudflareAutoConfig || got3.CloudflareConnected ||
		!slices.Equal(got3.Hosts, []string{"shop.example.com"}) || len(got3.Domains) != 1 || got3.Domains[0].State != "MANUAL" || got3.Domains[0].Reason == nil {
		t.Errorf("manual off summary = %+v", got3)
	}
}

func TestBusyAndDeletingRefusals(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "tunnel")

	if _, err := w.mgr.AddDomain(ctx, 999, "shop.example.com"); !errors.As(err, new(domains.NotFound)) {
		t.Errorf("unknown project = %v, want NotFound", err)
	}

	w.exec(`INSERT INTO project_deletions (project_id, name, requested_by, status, heartbeat_at) VALUES (1, 'shop', 'admin', 'running', CURRENT_TIMESTAMP)`)
	for _, call := range []error{
		func() error { _, err := w.mgr.AddDomain(ctx, 1, "shop.example.com"); return err }(),
		func() error { _, err := w.mgr.RemoveDomain(ctx, 1, "shop.example.com"); return err }(),
		func() error { _, err := w.mgr.SetDefaultSubdomain(ctx, 1, false); return err }(),
		func() error { _, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, false); return err }(),
	} {
		var busy domains.Busy
		if !errors.As(call, &busy) || busy.Msg != "shop is being deleted" {
			t.Errorf("while deleting = %v", call)
		}
	}
	w.exec(`DELETE FROM project_deletions`)

	w.exec(`INSERT INTO deploys (project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (1, 2, 'deploy', 'in_flight', 'aaa', 'refs/heads/main', CURRENT_TIMESTAMP)`)
	_, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
	var busy domains.Busy
	if !errors.As(err, &busy) || busy.Msg != "deploy #2 is in flight; wait for #2" {
		t.Errorf("busy deploy = %v", err)
	}
	w.exec(`UPDATE deploys SET kind = 'restore', status = 'queued' WHERE number = 2`)
	_, err = w.mgr.SetCloudflareAutoConfig(ctx, 1, false)
	if !errors.As(err, &busy) || busy.Msg != "restore #2 is queued; wait for #2" {
		t.Errorf("busy restore = %v", err)
	}
	w.exec(`DELETE FROM deploys`)

	for _, status := range []string{"queued", "running"} {
		w.exec(`DELETE FROM project_copies`)
		w.exec(`INSERT INTO project_copies (from_project_id, from_name, to_name, sha, requested_by, status) VALUES (1, 'shop', 'store', 'aaa', 'admin', ?)`, status)
		for _, call := range []error{
			func() error { _, err := w.mgr.AddDomain(ctx, 1, "shop.example.com"); return err }(),
			func() error { _, err := w.mgr.RemoveDomain(ctx, 1, "shop.example.com"); return err }(),
			func() error { _, err := w.mgr.SetDefaultSubdomain(ctx, 1, false); return err }(),
			func() error { _, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, false); return err }(),
		} {
			if !errors.As(call, &busy) || busy.Msg != "shop is being copied to store; wait for the copy" {
				t.Errorf("copy status %s = %v", status, call)
			}
		}
	}
	w.exec(`UPDATE project_copies SET status = 'go'`)
	if _, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, false); err != nil {
		t.Errorf("completed copy blocked mutation: %v", err)
	}
}

func TestAddDomainValidation(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "tunnel")
	w.exec(`UPDATE projects SET domains = '["shop.example.com"]' WHERE id = 1`)
	w.exec(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES (2, 'blog', 'web', '["web"]', '["blog.example.com"]', '/up', 3000)`)

	for _, tc := range []struct {
		raw, wantSubstr string
	}{
		{"not a host", "valid hostname"},
		{"shop.svnmns.com", "default_subdomain"},
		{"ADMIN.svnmns.com", "reserved"},
		{"hooks.svnmns.com", "reserved"},
		{"  Shop.Example.COM ", "already on shop"},
		{"blog.example.com", "blog.example.com already belongs to project blog"},
		{"blog.svnmns.com", "blog.svnmns.com already belongs to project blog"},
	} {
		_, err := w.mgr.AddDomain(ctx, 1, tc.raw)
		var refused models.Refused
		if !errors.As(err, &refused) || !strings.Contains(refused.Msg, tc.wantSubstr) {
			t.Errorf("AddDomain(%q) = %v, want Refused containing %q", tc.raw, err, tc.wantSubstr)
		}
	}
}

func TestAddDomainUnserved(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	board, stop := w.hub.Listen("flight_board")
	defer stop()

	p, err := w.mgr.AddDomain(ctx, 1, "  Shop.Example.COM ")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Domains.V, []string{"shop.example.com"}) || p.DomainStates.V["shop.example.com"].State != "AFTER FIRST GO" {
		t.Errorf("unserved add = %+v", p)
	}
	if len(w.prov.events) != 0 || len(w.docker.calls) != 0 {
		t.Errorf("unserved touched external systems: prov=%v docker=%v", w.prov.events, w.docker.calls)
	}
	select {
	case <-board:
	case <-time.After(time.Second):
		t.Error("board not refreshed")
	}

	w.exec(`UPDATE projects SET cloudflare_auto_config = 0 WHERE id = 1`)
	p, err = w.mgr.AddDomain(ctx, 1, "manual.example.com")
	if err != nil || p.DomainStates.V["manual.example.com"].State != "MANUAL" {
		t.Fatalf("unserved manual add = %+v, %v", p, err)
	}

	w.exec(`UPDATE projects SET maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
	w.prov.pushErr = &cloudflare.Error{Msg: "tunnel down"}
	_, err = w.mgr.AddDomain(ctx, 1, "maint.example.com")
	if !errors.As(err, new(domains.Failed)) {
		t.Fatalf("maintenance fail = %v", err)
	}
	if reloaded := w.project(1); slices.Contains(reloaded.Domains.V, "maint.example.com") {
		t.Errorf("DB not rolled back after maintenance route failure: %+v", reloaded.Domains.V)
	}
}

func TestAddDomainServedOrderingAndRollbacks(t *testing.T) {
	ctx := context.Background()

	t.Run("happy path ordering with maintenance", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.prov.ensure["shop.example.com"] = dns.PointResult{State: models.DomainState{State: "DNS PENDING", Reason: "pending"}, Action: dns.PointCreated}

		p, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
		if err != nil {
			t.Fatal(err)
		}
		wantEvents := []string{"ensure:shop.example.com", "docker:cat", "docker:deploy:shop.svnmns.com,shop.example.com", "push_routes"}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
		if p.DomainStates.V["shop.example.com"].State != "DNS PENDING" {
			t.Errorf("state = %+v", p.DomainStates.V)
		}
	})

	t.Run("DNS failure stops before proxy and DB", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.prov.ensure["bad.example.com"] = dns.PointResult{State: models.DomainState{State: "NO-GO", Reason: "foreign record"}, Action: dns.PointUnchanged}

		_, err := w.mgr.AddDomain(ctx, 1, "bad.example.com")
		var failed domains.Failed
		if !errors.As(err, &failed) || !strings.Contains(failed.Msg, "foreign record") {
			t.Fatalf("err = %v", err)
		}
		if len(w.docker.calls) != 0 || len(w.project(1).Domains.V) != 0 {
			t.Errorf("touched proxy %v or db %v", w.docker.calls, w.project(1).Domains.V)
		}
	})

	t.Run("ReadState failure rolls back created DNS only", func(t *testing.T) {
		for _, tc := range []struct {
			action  dns.PointAction
			removed bool
		}{{dns.PointCreated, true}, {dns.PointUnchanged, false}} {
			w := newWorld(t, "per_host")
			w.markServed(1)
			w.docker.catErr = true
			w.prov.ensure["shop.example.com"] = dns.PointResult{State: models.DomainState{State: "DNS OK"}, Action: tc.action}

			_, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
			if !errors.As(err, new(domains.Failed)) {
				t.Fatalf("action=%v err = %v", tc.action, err)
			}
			if gotRemoved := slices.Contains(w.prov.removed, "shop.example.com"); gotRemoved != tc.removed {
				t.Errorf("action=%v removed=%v, want %v", tc.action, w.prov.removed, tc.removed)
			}
			if len(w.project(1).Domains.V) != 0 {
				t.Errorf("DB mutated: %v", w.project(1).Domains.V)
			}
		}
	})

	t.Run("SetHosts failure rolls back created DNS only", func(t *testing.T) {
		for _, tc := range []struct {
			action  dns.PointAction
			removed bool
		}{{dns.PointCreated, true}, {dns.PointUnchanged, false}} {
			w := newWorld(t, "per_host")
			w.markServed(1)
			w.docker.setErr = func([]string) error { return errors.New("proxy conflict") }
			w.prov.ensure["shop.example.com"] = dns.PointResult{State: models.DomainState{State: "DNS OK"}, Action: tc.action}

			_, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
			if !errors.As(err, new(domains.Failed)) {
				t.Fatalf("action=%v err = %v", tc.action, err)
			}
			if gotRemoved := slices.Contains(w.prov.removed, "shop.example.com"); gotRemoved != tc.removed {
				t.Errorf("action=%v removed=%v", tc.action, w.prov.removed)
			}
			if len(w.project(1).Domains.V) != 0 {
				t.Errorf("DB mutated: %v", w.project(1).Domains.V)
			}
		}
	})

	t.Run("missing service in kamal-proxy succeeds without SetHosts", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.docker.state = proxyStateJSON(map[string][]string{"other-web": {"other.svnmns.com"}})

		p, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
		if err != nil {
			t.Fatal(err)
		}
		wantEvents := []string{"ensure:shop.example.com", "docker:cat"}
		if !slices.Equal(w.prov.events, wantEvents) || !slices.Equal(p.Domains.V, []string{"shop.example.com"}) {
			t.Errorf("events=%v domains=%v", w.prov.events, p.Domains.V)
		}
	})

	t.Run("PushRoutes failure rolls back DB, proxy, and created DNS", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.prov.pushErr = &cloudflare.Error{Msg: "rate limited"}

		_, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v", err)
		}
		wantEvents := []string{
			"ensure:shop.example.com",
			"docker:cat",
			"docker:deploy:shop.svnmns.com,shop.example.com",
			"push_routes",
			"push_routes",
			"docker:deploy:shop.svnmns.com",
			"remove:shop.example.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
		if len(w.project(1).Domains.V) != 0 {
			t.Errorf("DB not rolled back: %+v", w.project(1).Domains.V)
		}
	})

	t.Run("DB failure rolls back proxy and created DNS", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`CREATE TRIGGER fail_update BEFORE UPDATE OF domains ON projects BEGIN SELECT RAISE(ABORT, 'disk full'); END`)

		_, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
		if err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatalf("err = %v", err)
		}
		wantEvents := []string{
			"ensure:shop.example.com",
			"docker:cat",
			"docker:deploy:shop.svnmns.com,shop.example.com",
			"docker:deploy:shop.svnmns.com",
			"remove:shop.example.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
	})

	t.Run("auto-config off skips DNS", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET cloudflare_auto_config = 0 WHERE id = 1`)

		p, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
		if err != nil {
			t.Fatal(err)
		}
		if len(w.prov.ensured) != 0 || p.DomainStates.V["shop.example.com"].State != "MANUAL" {
			t.Errorf("ensured=%v states=%+v", w.prov.ensured, p.DomainStates.V)
		}
	})
}

func TestRemoveDomain(t *testing.T) {
	ctx := context.Background()

	t.Run("validations", func(t *testing.T) {
		w := newWorld(t, "tunnel")
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', default_subdomain = 0 WHERE id = 1`)

		_, err := w.mgr.RemoveDomain(ctx, 1, "shop.svnmns.com")
		var refused models.Refused
		if !errors.As(err, &refused) || !strings.Contains(refused.Msg, "default_subdomain") {
			t.Errorf("default host = %v", err)
		}
		_, err = w.mgr.RemoveDomain(ctx, 1, "missing.example.com")
		if !errors.As(err, new(domains.NotFound)) {
			t.Errorf("missing = %v", err)
		}
		_, err = w.mgr.RemoveDomain(ctx, 1, "shop.example.com")
		if !errors.As(err, &refused) || !strings.Contains(refused.Msg, "last domain") {
			t.Errorf("last domain = %v", err)
		}
	})

	t.Run("unserved skips proxy and DNS", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', domain_states = '{"shop.example.com":{"state":"AFTER FIRST GO"}}' WHERE id = 1`)
		p, err := w.mgr.RemoveDomain(ctx, 1, "  SHOP.EXAMPLE.COM ")
		if err != nil || len(p.Domains.V) != 0 || len(p.DomainStates.V) != 0 {
			t.Fatalf("unserved remove = %+v, %v", p, err)
		}
		if len(w.prov.events) != 0 || len(w.docker.calls) != 0 {
			t.Errorf("touched external: %v %v", w.prov.events, w.docker.calls)
		}
	})

	t.Run("served happy path ordering", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', domain_states = '{"shop.example.com":{"state":"DNS OK"}}', maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})

		p, err := w.mgr.RemoveDomain(ctx, 1, "shop.example.com")
		if err != nil {
			t.Fatal(err)
		}
		wantEvents := []string{"docker:cat", "docker:deploy:shop.svnmns.com", "push_routes", "remove:shop.example.com"}
		if !slices.Equal(w.prov.events, wantEvents) || len(p.Domains.V) != 0 || len(p.DomainStates.V) != 0 {
			t.Errorf("events=%v project=%+v", w.prov.events, p)
		}
	})

	t.Run("served SetHosts failure stops before DB and DNS", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]' WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})
		w.docker.setErr = func([]string) error { return errors.New("proxy down") }

		_, err := w.mgr.RemoveDomain(ctx, 1, "shop.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v", err)
		}
		if len(w.prov.removed) != 0 || !slices.Equal(w.project(1).Domains.V, []string{"shop.example.com"}) {
			t.Errorf("mutated after proxy fail: removed=%v domains=%v", w.prov.removed, w.project(1).Domains.V)
		}
	})

	t.Run("served RemoveDomain failure rolls back DB, proxy, and maintenance routes", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', domain_states = '{"shop.example.com":{"state":"DNS OK"}}', maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})
		w.prov.removeErr["shop.example.com"] = &cloudflare.Error{Msg: "API error"}

		_, err := w.mgr.RemoveDomain(ctx, 1, "shop.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v", err)
		}
		wantEvents := []string{
			"docker:cat",
			"docker:deploy:shop.svnmns.com",
			"push_routes",
			"remove:shop.example.com",
			"push_routes",
			"docker:deploy:shop.svnmns.com,shop.example.com",
			"restore:shop.example.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
		reloaded := w.project(1)
		if !slices.Equal(reloaded.Domains.V, []string{"shop.example.com"}) || reloaded.DomainStates.V["shop.example.com"].State != "DNS OK" {
			t.Errorf("DB not restored: %+v", reloaded)
		}
	})

	t.Run("served PushRoutes failure rolls back DB and proxy without removing DNS", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', domain_states = '{"shop.example.com":{"state":"DNS OK"}}', maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})
		w.prov.pushErr = &cloudflare.Error{Msg: "routes failed"}

		_, err := w.mgr.RemoveDomain(ctx, 1, "shop.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v", err)
		}
		wantEvents := []string{
			"docker:cat",
			"docker:deploy:shop.svnmns.com",
			"push_routes",
			"push_routes",
			"docker:deploy:shop.svnmns.com,shop.example.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) || len(w.prov.removed) != 0 {
			t.Errorf("events=%v removed=%v", w.prov.events, w.prov.removed)
		}
		if !slices.Equal(w.project(1).Domains.V, []string{"shop.example.com"}) {
			t.Errorf("DB not rolled back: %+v", w.project(1).Domains.V)
		}
	})

	t.Run("served auto-config off skips RemoveDomain", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', cloudflare_auto_config = 0 WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})

		if _, err := w.mgr.RemoveDomain(ctx, 1, "shop.example.com"); err != nil {
			t.Fatal(err)
		}
		if len(w.prov.removed) != 0 {
			t.Errorf("RemoveDomain called with auto-config off: %v", w.prov.removed)
		}
	})
}

func TestSetDefaultSubdomain(t *testing.T) {
	ctx := context.Background()

	t.Run("idempotent no-op", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		if _, err := w.mgr.SetDefaultSubdomain(ctx, 1, true); err != nil {
			t.Fatal(err)
		}
		if len(w.prov.events) != 0 || len(w.docker.calls) != 0 {
			t.Errorf("no-op ran external calls: %v %v", w.prov.events, w.docker.calls)
		}
	})

	t.Run("turning off requires custom domain", func(t *testing.T) {
		w := newWorld(t, "per_host")
		_, err := w.mgr.SetDefaultSubdomain(ctx, 1, false)
		if !errors.As(err, new(models.Refused)) {
			t.Errorf("err = %v, want Refused", err)
		}
	})

	t.Run("turning off served removes legacy default host and orders proxy before DNS", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.svnmns.com","shop.example.com"]', domain_states = '{"shop.svnmns.com":{"state":"DNS OK"},"shop.example.com":{"state":"DNS OK"}}', maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})

		p, err := w.mgr.SetDefaultSubdomain(ctx, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		wantEvents := []string{"docker:cat", "docker:deploy:shop.example.com", "push_routes", "remove:shop.svnmns.com"}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
		if p.DefaultSubdomain || !slices.Equal(p.Domains.V, []string{"shop.example.com"}) {
			t.Errorf("project = %+v", p)
		}
		if _, hasLegacy := p.DomainStates.V["shop.svnmns.com"]; hasLegacy {
			t.Errorf("legacy own host stayed in domain_states: %+v", p.DomainStates.V)
		}
	})

	t.Run("turning off rollback on DNS error", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]' WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})
		w.prov.removeErr["shop.svnmns.com"] = &cloudflare.Error{Msg: "denied"}

		_, err := w.mgr.SetDefaultSubdomain(ctx, 1, false)
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v", err)
		}
		if !w.project(1).DefaultSubdomain {
			t.Error("DB did not roll back default_subdomain=true")
		}
		wantEvents := []string{"docker:cat", "docker:deploy:shop.example.com", "remove:shop.svnmns.com", "docker:deploy:shop.svnmns.com,shop.example.com", "restore:shop.svnmns.com"}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
	})

	t.Run("turning on refuses when owned by another project", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', default_subdomain = 0 WHERE id = 1`)
		w.exec(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES (2, 'blog', 'web', '["web"]', '["shop.svnmns.com"]', '/up', 3000)`)
		_, err := w.mgr.SetDefaultSubdomain(ctx, 1, true)
		var refused models.Refused
		if !errors.As(err, &refused) || !strings.Contains(refused.Msg, "shop.svnmns.com already belongs to project blog") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("turning on served ensures DNS first and rolls back on proxy fail", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', default_subdomain = 0 WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.example.com"}})
		w.docker.setErr = func([]string) error { return errors.New("boom") }

		_, err := w.mgr.SetDefaultSubdomain(ctx, 1, true)
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v", err)
		}
		wantEvents := []string{"ensure:shop.svnmns.com", "docker:cat", "docker:deploy:shop.svnmns.com,shop.example.com", "docker:deploy:shop.example.com", "remove:shop.svnmns.com"}
		if !slices.Equal(w.prov.events, wantEvents) || w.project(1).DefaultSubdomain {
			t.Errorf("events=%v default=%v", w.prov.events, w.project(1).DefaultSubdomain)
		}
	})

	t.Run("turning on served happy path", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', default_subdomain = 0 WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.example.com"}})

		p, err := w.mgr.SetDefaultSubdomain(ctx, 1, true)
		if err != nil || !p.DefaultSubdomain {
			t.Fatalf("= %+v, %v", p, err)
		}
		wantEvents := []string{"ensure:shop.svnmns.com", "docker:cat", "docker:deploy:shop.svnmns.com,shop.example.com"}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
	})

	t.Run("turning off in wildcard mode skips RemoveDomain", func(t *testing.T) {
		w := newWorld(t, "wildcard")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]' WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})
		w.prov.removeErr["shop.svnmns.com"] = errors.New("should not be called")

		p, err := w.mgr.SetDefaultSubdomain(ctx, 1, false)
		if err != nil || p.DefaultSubdomain {
			t.Fatalf("= %+v, %v", p, err)
		}
		if len(w.prov.removed) != 0 {
			t.Errorf("wildcard SetDefaultSubdomain(false) removed = %v, want none", w.prov.removed)
		}
	})
}

func TestSetCloudflareAutoConfig(t *testing.T) {
	ctx := context.Background()

	t.Run("turning off never deletes DNS and marks custom domains MANUAL", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com","www.shop.example.com"]', domain_states = '{"shop.example.com":{"state":"DNS OK"}}' WHERE id = 1`)

		p, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		if p.CloudflareAutoConfig || len(w.prov.events) != 0 {
			t.Fatalf("auto=%v events=%v", p.CloudflareAutoConfig, w.prov.events)
		}
		for _, d := range []string{"shop.example.com", "www.shop.example.com"} {
			if st := p.DomainStates.V[d]; st.State != "MANUAL" || st.Reason != "Cloudflare auto-config is off; manage DNS yourself" {
				t.Errorf("%s state = %+v", d, st)
			}
		}
		if _, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, false); err != nil || len(w.prov.events) != 0 {
			t.Errorf("idempotent off failed: %v %v", err, w.prov.events)
		}
	})

	t.Run("turning on unserved sets AFTER FIRST GO", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', cloudflare_auto_config = 0 WHERE id = 1`)
		p, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, true)
		if err != nil || !p.CloudflareAutoConfig || p.DomainStates.V["shop.example.com"].State != "AFTER FIRST GO" || len(w.prov.events) != 0 {
			t.Errorf("= %+v, %v, events=%v", p, err, w.prov.events)
		}
	})

	t.Run("turning on served disconnected sets MANUAL", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.prov.configured = false
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', cloudflare_auto_config = 0 WHERE id = 1`)
		p, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, true)
		if err != nil || !p.CloudflareAutoConfig || p.DomainStates.V["shop.example.com"].State != "MANUAL" || p.DomainStates.V["shop.example.com"].Reason != "Cloudflare isn't connected" {
			t.Errorf("= %+v, %v", p, err)
		}
	})

	t.Run("turning on served partial failure rolls back only newly created records", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["a.example.com","b.example.com"]', cloudflare_auto_config = 0 WHERE id = 1`)
		w.prov.ensure["shop.svnmns.com"] = dns.PointResult{State: models.DomainState{State: "DNS OK"}, Action: dns.PointUnchanged}
		w.prov.ensure["a.example.com"] = dns.PointResult{State: models.DomainState{State: "DNS OK"}, Action: dns.PointCreated}
		w.prov.ensure["b.example.com"] = dns.PointResult{State: models.DomainState{State: "NO-GO", Reason: "foreign"}, Action: dns.PointUnchanged}

		_, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, true)
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v", err)
		}
		if !slices.Equal(w.prov.removed, []string{"a.example.com"}) {
			t.Errorf("removed = %v, want only [a.example.com]", w.prov.removed)
		}
		if w.project(1).CloudflareAutoConfig {
			t.Error("DB flipped cloudflare_auto_config on failure")
		}
	})

	t.Run("turning on served happy path points default and custom", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["a.example.com"]', cloudflare_auto_config = 0 WHERE id = 1`)
		p, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, true)
		if err != nil || !p.CloudflareAutoConfig || p.DomainStates.V["a.example.com"].State != "DNS OK" {
			t.Fatalf("= %+v, %v", p, err)
		}
		if !slices.Equal(w.prov.ensured, []string{"shop.svnmns.com", "a.example.com"}) {
			t.Errorf("ensured = %v", w.prov.ensured)
		}
	})
}

func TestPointFirstServe(t *testing.T) {
	ctx := context.Background()

	t.Run("skips when auto-config off", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', cloudflare_auto_config = 0, domain_states = '{"shop.example.com":{"state":"MANUAL"}}' WHERE id = 1`)
		if err := w.mgr.PointFirstServe(ctx, w.inst(), w.project(1)); err != nil {
			t.Fatal(err)
		}
		if len(w.prov.ensured) != 0 || w.project(1).DomainStates.V["shop.example.com"].State != "MANUAL" {
			t.Errorf("ensured=%v state=%+v", w.prov.ensured, w.project(1).DomainStates.V)
		}
	})

	t.Run("points default in per_host and custom domains", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]' WHERE id = 1`)
		board, stop := w.hub.Listen("flight_board")
		defer stop()
		if err := w.mgr.PointFirstServe(ctx, w.inst(), w.project(1)); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(w.prov.ensured, []string{"shop.svnmns.com", "shop.example.com"}) {
			t.Errorf("ensured = %v", w.prov.ensured)
		}
		if states := w.project(1).DomainStates.V; len(states) != 1 || states["shop.example.com"].State != "DNS OK" {
			t.Errorf("states = %+v", states)
		}
		select {
		case <-board:
		case <-time.After(time.Second):
			t.Error("board not refreshed")
		}
	})

	t.Run("skips default when default_subdomain off", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', default_subdomain = 0 WHERE id = 1`)
		if err := w.mgr.PointFirstServe(ctx, w.inst(), w.project(1)); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(w.prov.ensured, []string{"shop.example.com"}) {
			t.Errorf("ensured = %v", w.prov.ensured)
		}
	})

	t.Run("records non-OK default_subdomain state so Summary surfaces it", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]' WHERE id = 1`)
		w.prov.ensure["shop.svnmns.com"] = dns.PointResult{
			State: models.DomainState{State: "NO-GO", Reason: "shop.svnmns.com has a record Houston didn't create"},
		}
		if err := w.mgr.PointFirstServe(ctx, w.inst(), w.project(1)); err != nil {
			t.Fatal(err)
		}
		p := w.project(1)
		if got := p.DomainStates.V["shop.svnmns.com"]; got.State != "NO-GO" || !strings.Contains(got.Reason, "record Houston didn't create") {
			t.Fatalf("stored default state = %+v", got)
		}
		sum, err := w.mgr.Summary(ctx, w.inst(), p)
		if err != nil {
			t.Fatal(err)
		}
		if len(sum.Domains) != 2 || sum.Domains[0].Host != "shop.svnmns.com" || sum.Domains[0].State != "NO-GO" || sum.Domains[0].Reason == nil || !strings.Contains(*sum.Domains[0].Reason, "record Houston didn't create") {
			t.Errorf("summary = %+v", sum.Domains)
		}
	})
}

func TestConcurrentMutationsSerialized(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.markServed(1)
	w.prov.onEnsure = func(string) { time.Sleep(20 * time.Millisecond) }

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = w.mgr.AddDomain(ctx, 1, "one.example.com")
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = w.mgr.AddDomain(ctx, 1, "two.example.com")
	}()
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("errs = %v", errs)
	}
	got := slices.Clone(w.project(1).Domains.V)
	slices.Sort(got)
	if !slices.Equal(got, []string{"one.example.com", "two.example.com"}) {
		t.Errorf("domains = %v, want both saved without lost update", got)
	}
}

func TestConcurrentCrossProjectAddDomainSerialized(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.exec(`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES (2, 'blog', 'web', '["web"]', '[]', '{}', '/up', 3000)`)
	w.markServed(1)
	w.markServed(2)
	w.docker.state = proxyStateJSON(map[string][]string{
		"shop-web": {"shop.svnmns.com"},
		"blog-web": {"blog.svnmns.com"},
	})
	w.prov.onEnsure = func(string) { time.Sleep(25 * time.Millisecond) }

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = w.mgr.AddDomain(ctx, 1, "shared.example.com")
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = w.mgr.AddDomain(ctx, 2, "shared.example.com")
	}()
	wg.Wait()

	var okCount, refusedCount int
	for _, err := range errs {
		if err == nil {
			okCount++
			continue
		}
		var refused models.Refused
		if errors.As(err, &refused) && strings.Contains(refused.Msg, "already belongs to project") {
			refusedCount++
		} else {
			t.Errorf("unexpected error: %v", err)
		}
	}
	if okCount != 1 || refusedCount != 1 {
		t.Fatalf("ok=%d refused=%d errs=%v, want 1 ok and 1 Refused", okCount, refusedCount, errs)
	}
	has1 := slices.Contains(w.project(1).Domains.V, "shared.example.com")
	has2 := slices.Contains(w.project(2).Domains.V, "shared.example.com")
	if has1 == has2 {
		t.Errorf("ownership shop=%v blog=%v, want exactly one owner", has1, has2)
	}
	if (errs[0] == nil) != has1 || (errs[1] == nil) != has2 {
		t.Errorf("winner mismatch errs=%v shop=%v blog=%v", errs, has1, has2)
	}
}

func boolPtr(v bool) *bool { return &v }

func TestUpdateSettingsSimultaneous(t *testing.T) {
	ctx := context.Background()

	t.Run("default off and auto on rolls back created DNS when kamal-proxy fails", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["a.example.com","b.example.com"]', default_subdomain = 1, cloudflare_auto_config = 0 WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "a.example.com", "b.example.com"}})
		w.prov.ensure["a.example.com"] = dns.PointResult{State: models.DomainState{State: "DNS OK"}, Action: dns.PointCreated}
		w.prov.ensure["b.example.com"] = dns.PointResult{State: models.DomainState{State: "DNS OK"}, Action: dns.PointUnchanged}
		w.docker.setErr = func([]string) error { return errors.New("proxy crashed") }

		_, err := w.mgr.UpdateSettings(ctx, 1, boolPtr(false), boolPtr(true))
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		if !slices.Equal(w.prov.ensured, []string{"a.example.com", "b.example.com"}) {
			t.Errorf("ensured = %v, want only active custom domains", w.prov.ensured)
		}
		if !slices.Equal(w.prov.removed, []string{"a.example.com"}) {
			t.Errorf("removed = %v, want only newly created [a.example.com]", w.prov.removed)
		}
		p := w.project(1)
		if !p.DefaultSubdomain || p.CloudflareAutoConfig {
			t.Errorf("DB mutated on proxy failure: default=%v auto=%v", p.DefaultSubdomain, p.CloudflareAutoConfig)
		}
	})

	t.Run("default on and auto on rolls back DB, proxy, and created DNS on maintenance route error", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["a.example.com"]', default_subdomain = 0, cloudflare_auto_config = 0, maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"a.example.com"}})
		w.prov.pushErr = &cloudflare.Error{Msg: "tunnel down"}

		_, err := w.mgr.UpdateSettings(ctx, 1, boolPtr(true), boolPtr(true))
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		wantEvents := []string{
			"ensure:shop.svnmns.com",
			"ensure:a.example.com",
			"docker:cat",
			"docker:deploy:shop.svnmns.com,a.example.com",
			"push_routes",
			"push_routes",
			"docker:deploy:a.example.com",
			"remove:a.example.com",
			"remove:shop.svnmns.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
		p := w.project(1)
		if p.DefaultSubdomain || p.CloudflareAutoConfig {
			t.Errorf("DB not rolled back: default=%v auto=%v", p.DefaultSubdomain, p.CloudflareAutoConfig)
		}
	})

	t.Run("default off and auto off skips DNS and rolls back DB and proxy on maintenance route error", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["a.example.com"]', default_subdomain = 1, cloudflare_auto_config = 1, maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "a.example.com"}})
		w.prov.pushErr = &cloudflare.Error{Msg: "tunnel down"}

		_, err := w.mgr.UpdateSettings(ctx, 1, boolPtr(false), boolPtr(false))
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		wantEvents := []string{
			"docker:cat",
			"docker:deploy:a.example.com",
			"push_routes",
			"push_routes",
			"docker:deploy:shop.svnmns.com,a.example.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
		p := w.project(1)
		if !p.DefaultSubdomain || !p.CloudflareAutoConfig {
			t.Errorf("DB not rolled back: default=%v auto=%v", p.DefaultSubdomain, p.CloudflareAutoConfig)
		}
	})

	t.Run("unserved default on and auto on sets AFTER FIRST GO and rolls back on maintenance route error", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.exec(`UPDATE projects SET domains = '["a.example.com"]', default_subdomain = 0, cloudflare_auto_config = 0, maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.prov.pushErr = &cloudflare.Error{Msg: "tunnel down"}

		_, err := w.mgr.UpdateSettings(ctx, 1, boolPtr(true), boolPtr(true))
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		p := w.project(1)
		if p.DefaultSubdomain || p.CloudflareAutoConfig {
			t.Errorf("DB not rolled back: default=%v auto=%v", p.DefaultSubdomain, p.CloudflareAutoConfig)
		}

		w.prov.pushErr = nil
		updated, err := w.mgr.UpdateSettings(ctx, 1, boolPtr(true), boolPtr(true))
		if err != nil {
			t.Fatal(err)
		}
		if !updated.DefaultSubdomain || !updated.CloudflareAutoConfig || updated.DomainStates.V["a.example.com"].State != "AFTER FIRST GO" {
			t.Errorf("updated = %+v", updated)
		}
	})

	t.Run("served disconnected default off and auto on updates proxy and marks MANUAL", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.prov.configured = false
		w.exec(`UPDATE projects SET domains = '["a.example.com"]', default_subdomain = 1, cloudflare_auto_config = 0 WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "a.example.com"}})

		updated, err := w.mgr.UpdateSettings(ctx, 1, boolPtr(false), boolPtr(true))
		if err != nil {
			t.Fatal(err)
		}
		if updated.DefaultSubdomain || !updated.CloudflareAutoConfig || updated.DomainStates.V["a.example.com"].State != "MANUAL" ||
			updated.DomainStates.V["a.example.com"].Reason != "Cloudflare isn't connected" {
			t.Errorf("updated = %+v", updated)
		}
		wantEvents := []string{"docker:cat", "docker:deploy:a.example.com"}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
	})
}

func TestDomainLeaseBlocksDeployClaimAndDeleteDuringMutation(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	w := newWorld(t, "per_host")
	w.markServed(1)

	var startErr, delErr error
	var claimedDuring *models.Started
	var leaseToken string
	w.prov.onEnsure = func(string) {
		w.db.Read.QueryRow(`SELECT domain_lease_token FROM projects WHERE id = 1`).Scan(&leaseToken)
		w.exec(`INSERT INTO deploys (project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (1, 2, 'deploy', 'queued', ?, 'refs/heads/main', ?)`, strings.Repeat("a", 40), now)
		_ = w.db.Tx(ctx, func(tx *db.Tx) error {
			var err error
			claimedDuring, err = models.ClaimNext(ctx, tx, "houston-runner-1", now)
			return err
		})
		_ = w.db.Tx(ctx, func(tx *db.Tx) error {
			p, err := models.New(tx).ProjectByID(ctx, 1)
			if err != nil {
				return err
			}
			_, startErr = models.StartDeploy(ctx, tx, p, strings.Repeat("b", 40), "refs/heads/main", now)
			return nil
		})
		_ = w.db.Tx(ctx, func(tx *db.Tx) error {
			p, err := models.New(tx).ProjectByID(ctx, 1)
			if err != nil {
				return err
			}
			_, delErr = models.RequestDeletion(ctx, tx, p, "shop", false, "admin", now)
			return nil
		})
	}

	updated, err := w.mgr.AddDomain(ctx, 1, "app.example.com")
	if err != nil {
		t.Fatalf("AddDomain failed: %v", err)
	}
	if !slices.Contains(updated.Domains.V, "app.example.com") {
		t.Fatalf("domains = %v", updated.Domains.V)
	}
	if leaseToken == "" {
		t.Error("domain_lease_token was empty during onEnsure")
	}
	if claimedDuring != nil && claimedDuring.Deploy.ID != 0 {
		t.Errorf("ClaimNext claimed deploy during active domain mutation: %+v", claimedDuring)
	}
	if !errors.As(startErr, new(models.Refused)) || !strings.Contains(startErr.Error(), "domains are being updated") {
		t.Errorf("StartDeploy during mutation = %v, want Refused", startErr)
	}
	if !errors.As(delErr, new(models.Refused)) || !strings.Contains(delErr.Error(), "domains are being updated") {
		t.Errorf("RequestDeletion during mutation = %v, want Refused", delErr)
	}

	var afterToken string
	w.db.Read.QueryRow(`SELECT domain_lease_token FROM projects WHERE id = 1`).Scan(&afterToken)
	if afterToken != "" {
		t.Errorf("lease not released after AddDomain: %q", afterToken)
	}

	var claimedAfter *models.Started
	if err := w.db.Tx(ctx, func(tx *db.Tx) (err error) {
		claimedAfter, err = models.ClaimNext(ctx, tx, "houston-runner-1", now.Add(time.Second))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if claimedAfter == nil || claimedAfter.Deploy.Number != 2 {
		t.Errorf("ClaimNext after lease release = %+v, want deploy #2", claimedAfter)
	}
}

func TestCrossProjectOwnershipRecheckedAtomicallyInSetDomainsTx(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.markServed(1)
	w.prov.onEnsure = func(string) {
		w.exec(`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES (2, 'blog', 'web', '["web"]', '["raced.example.com"]', '{}', '/up', 3000)`)
	}

	_, err := w.mgr.AddDomain(ctx, 1, "raced.example.com")
	var refused models.Refused
	if !errors.As(err, &refused) || !strings.Contains(refused.Msg, "raced.example.com already belongs to project blog") {
		t.Fatalf("AddDomain err = %v, want Refused for blog ownership", err)
	}
	if slices.Contains(w.project(1).Domains.V, "raced.example.com") {
		t.Errorf("shop claimed raced.example.com despite blog owning it: %v", w.project(1).Domains.V)
	}
	if !slices.Equal(w.prov.removed, []string{"raced.example.com"}) {
		t.Errorf("DNS not rolled back: removed=%v", w.prov.removed)
	}
}

func TestClientCancelAfterDNSAndDuringSetHosts(t *testing.T) {

	t.Run("cancel after DNS completes apply on non-cancellable context and releases lease", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		reqCtx, cancel := context.WithCancel(context.Background())
		w.prov.onEnsure = func(string) { cancel() }

		updated, err := w.mgr.AddDomain(reqCtx, 1, "keep.example.com")
		if err != nil {
			t.Fatalf("AddDomain failed after client cancel: %v", err)
		}
		if !slices.Contains(updated.Domains.V, "keep.example.com") {
			t.Errorf("domains = %v, want keep.example.com persisted", updated.Domains.V)
		}
		for i, err := range w.docker.seenCtxErrs {
			if err != nil {
				t.Errorf("docker call %d saw cancelled ctx: %v", i, err)
			}
		}
		var leaseToken string
		w.db.Read.QueryRow(`SELECT domain_lease_token FROM projects WHERE id = 1`).Scan(&leaseToken)
		if leaseToken != "" {
			t.Errorf("lease leaked after cancelled request: %q", leaseToken)
		}
	})

	t.Run("cancel during failing SetHosts still rolls back on fresh context", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		reqCtx, cancel := context.WithCancel(context.Background())
		firstCall := true
		w.docker.onHosts = func([]string) {
			if firstCall {
				firstCall = false
				cancel()
			}
		}
		w.docker.setErr = func(hosts []string) error {
			if slices.Contains(hosts, "drop.example.com") {
				return errors.New("proxy timeout")
			}
			return nil
		}

		_, err := w.mgr.AddDomain(reqCtx, 1, "drop.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		for i, err := range w.prov.seenCtxErrs {
			if err != nil {
				t.Errorf("provider call %d saw cancelled ctx: %v", i, err)
			}
		}
		for i, err := range w.docker.seenCtxErrs {
			if err != nil {
				t.Errorf("docker call %d saw cancelled ctx: %v", i, err)
			}
		}
		wantEvents := []string{
			"ensure:drop.example.com",
			"docker:cat",
			"docker:deploy:shop.svnmns.com,drop.example.com",
			"docker:deploy:shop.svnmns.com",
			"remove:drop.example.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
		var leaseToken string
		w.db.Read.QueryRow(`SELECT domain_lease_token FROM projects WHERE id = 1`).Scan(&leaseToken)
		if leaseToken != "" {
			t.Errorf("lease leaked after rollback: %q", leaseToken)
		}
	})
}

func TestFullStateRollbackOnUnknownOutcomeFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("SetHosts failure re-applies old hosts before removing created DNS", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.docker.setErr = func(hosts []string) error {
			if slices.Contains(hosts, "flaky.example.com") {
				return errors.New("timed out after applying")
			}
			return nil
		}

		_, err := w.mgr.AddDomain(ctx, 1, "flaky.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		wantEvents := []string{
			"ensure:flaky.example.com",
			"docker:cat",
			"docker:deploy:shop.svnmns.com,flaky.example.com",
			"docker:deploy:shop.svnmns.com",
			"remove:flaky.example.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
	})

	t.Run("RemoveDomain failure restores DB, maintenance routes, proxy, and DNS record", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["shop.example.com"]', maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})
		w.prov.removeErr["shop.example.com"] = errors.New("timed out after delete")

		_, err := w.mgr.RemoveDomain(ctx, 1, "shop.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		wantEvents := []string{
			"docker:cat",
			"docker:deploy:shop.svnmns.com",
			"push_routes",
			"remove:shop.example.com",
			"push_routes",
			"docker:deploy:shop.svnmns.com,shop.example.com",
			"restore:shop.example.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
		if !slices.Equal(w.project(1).Domains.V, []string{"shop.example.com"}) {
			t.Errorf("DB not restored: %v", w.project(1).Domains.V)
		}
	})

	t.Run("PushRoutes failure restores DB then re-pushes old routes", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.prov.pushFailAt = 1
		w.prov.pushErr = errors.New("timeout after applying routes")

		_, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		wantEvents := []string{
			"ensure:shop.example.com",
			"docker:cat",
			"docker:deploy:shop.svnmns.com,shop.example.com",
			"push_routes",
			"push_routes",
			"docker:deploy:shop.svnmns.com",
			"remove:shop.example.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
		if len(w.prov.pushSawHosts) != 2 || !slices.Equal(w.prov.pushSawHosts[1], []string{"shop.svnmns.com"}) {
			t.Errorf("rollback PushRoutes saw %v, want restored [shop.svnmns.com]", w.prov.pushSawHosts)
		}
	})

	t.Run("EnsureDomain repointed record restores Previous on downstream failure", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		prev := &cloudflare.Record{Type: "CNAME", Name: "repoint.example.com", Content: "old.cfargotunnel.com", Proxied: false, Comment: "managed-by:houston project:shop"}
		w.prov.ensure["repoint.example.com"] = dns.PointResult{
			State:    models.DomainState{State: "DNS OK"},
			Action:   dns.PointRepointed,
			Previous: prev,
		}
		w.docker.setErr = func(hosts []string) error {
			if slices.Contains(hosts, "repoint.example.com") {
				return errors.New("proxy failed")
			}
			return nil
		}

		_, err := w.mgr.AddDomain(ctx, 1, "repoint.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		if len(w.prov.restored) != 1 || w.prov.restored[0].Content != "old.cfargotunnel.com" || w.prov.restored[0].Proxied {
			t.Errorf("restored = %+v, want exact previous record", w.prov.restored)
		}
	})

	t.Run("EnsureDomain failed after attempting Point rolls back unknown DNS state", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.prov.ensure["uncertain.example.com"] = dns.PointResult{
			State:  models.DomainState{State: "CAN'T CHECK", Reason: "timed out"},
			Action: dns.PointUncertainCreate,
		}

		_, err := w.mgr.AddDomain(ctx, 1, "uncertain.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("err = %v, want Failed", err)
		}
		if !slices.Equal(w.prov.removed, []string{"uncertain.example.com"}) {
			t.Errorf("removed = %v, want uncertain.example.com cleaned up", w.prov.removed)
		}
	})

	t.Run("rollback errors are logged and included in returned error", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		var buf bytes.Buffer
		w.mgr.Log = slog.New(slog.NewTextHandler(&buf, nil))
		w.docker.setErr = func([]string) error { return errors.New("proxy down") }
		w.prov.removeErr["broken.example.com"] = errors.New("cf delete failed")

		_, err := w.mgr.AddDomain(ctx, 1, "broken.example.com")
		if err == nil || !strings.Contains(err.Error(), "rollback failed") || !strings.Contains(err.Error(), "cf delete failed") {
			t.Fatalf("err = %v, want rollback failure details", err)
		}
		if !strings.Contains(buf.String(), "cf delete failed") {
			t.Errorf("rollback error not logged: %q", buf.String())
		}
	})
}

func TestMaintenanceTurnedOnDuringDomainMutationPushesRoutes(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.markServed(1)
	w.prov.onEnsure = func(string) {
		w.exec(`UPDATE projects SET maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
	}

	updated, err := w.mgr.AddDomain(ctx, 1, "maint.example.com")
	if err != nil {
		t.Fatalf("AddDomain failed: %v", err)
	}
	if !updated.MaintenanceSince.Valid {
		t.Fatal("expected updated project to have maintenance on")
	}
	if w.prov.routePushes != 1 {
		t.Errorf("routePushes = %d, want 1 when maintenance turned on mid-mutation", w.prov.routePushes)
	}
	if len(w.prov.pushSawHosts) != 1 || !slices.Contains(w.prov.pushSawHosts[0], "maint.example.com") {
		t.Errorf("pushed hosts = %v, want maint.example.com included", w.prov.pushSawHosts)
	}
}

func TestCombinedPatchAutoOnDefaultOffRemovesDefaultDNSInPerHost(t *testing.T) {
	ctx := context.Background()

	t.Run("per_host removes default host DNS after proxy and routes", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["a.example.com"]', default_subdomain = 1, cloudflare_auto_config = 0, maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "a.example.com"}})

		updated, err := w.mgr.UpdateSettings(ctx, 1, boolPtr(false), boolPtr(true))
		if err != nil {
			t.Fatalf("UpdateSettings failed: %v", err)
		}
		if updated.DefaultSubdomain || !updated.CloudflareAutoConfig {
			t.Fatalf("updated = %+v", updated)
		}
		wantEvents := []string{
			"ensure:a.example.com",
			"docker:cat",
			"docker:deploy:a.example.com",
			"push_routes",
			"remove:shop.svnmns.com",
		}
		if !slices.Equal(w.prov.events, wantEvents) {
			t.Errorf("events = %v, want %v", w.prov.events, wantEvents)
		}
	})

	t.Run("wildcard mode does not remove default host DNS", func(t *testing.T) {
		w := newWorld(t, "wildcard")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["a.example.com"]', default_subdomain = 1, cloudflare_auto_config = 0 WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "a.example.com"}})

		if _, err := w.mgr.UpdateSettings(ctx, 1, boolPtr(false), boolPtr(true)); err != nil {
			t.Fatalf("UpdateSettings failed: %v", err)
		}
		if len(w.prov.removed) != 0 {
			t.Errorf("wildcard removed = %v, want none", w.prov.removed)
		}
	})
}

func newRealDNSWorld(t *testing.T, dnsMode string) (*world, *cloudflaretest.Fake) {
	t.Helper()
	keys, _ := crypt.ParseKeys(crypt.NewKey())
	crypt.Use(keys...)
	t.Cleanup(func() { crypt.Use() })
	w := newWorld(t, dnsMode)
	cf := cloudflaretest.New(t)
	cf.Zone("zbase", "svnmns.com", "active")
	cf.Zone("zcom", "example.com", "active")
	w.exec(`UPDATE installations SET cloudflare_zone_id = 'zbase', cloudflare_account_id = 'acct', tunnel_id = 'tun', cloudflare_api_token = ?, cloudflare_connected_at = CURRENT_TIMESTAMP WHERE id = 1`, crypt.Of("cf-token"))
	w.mgr.Provider = nil
	w.mgr.Cloudflare = cf.URL
	return w, cf
}

func TestSetCloudflareAutoConfigRollbackPreservesUnchangedRecordsRealDNS(t *testing.T) {
	ctx := context.Background()
	w, cf := newRealDNSWorld(t, "per_host")
	w.markServed(1)
	w.exec(`UPDATE projects SET domains = '["a.example.com","b.example.com","c.example.com","d.example.com"]', cloudflare_auto_config = 1 WHERE id = 1`)
	w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "a.example.com", "b.example.com", "c.example.com", "d.example.com"}})

	cf.Record("zbase", cloudflare.Record{Type: "CNAME", Name: "shop.svnmns.com", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:shop"})
	cf.Record("zcom", cloudflare.Record{Type: "CNAME", Name: "a.example.com", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:shop"})
	cf.Record("zcom", cloudflare.Record{Type: "CNAME", Name: "b.example.com", Content: "old.cfargotunnel.com", Proxied: false, Comment: "managed-by:houston project:shop"})
	cf.Record("zcom", cloudflare.Record{Type: "CNAME", Name: "d.example.com", Content: "1.2.3.4", Proxied: false, Comment: "hand-made"})

	if _, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, false); err != nil {
		t.Fatalf("turn off auto-config: %v", err)
	}
	_, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, true)
	if !errors.As(err, new(domains.Failed)) {
		t.Fatalf("turn on auto-config err = %v, want Failed", err)
	}
	if w.project(1).CloudflareAutoConfig {
		t.Fatal("DB flipped cloudflare_auto_config on despite failure")
	}

	baseRecs := cf.Records("zbase")
	if len(baseRecs) != 1 || baseRecs[0].Name != "shop.svnmns.com" || baseRecs[0].Content != "tun.cfargotunnel.com" {
		t.Errorf("default subdomain record after rollback = %+v, want unchanged record preserved", baseRecs)
	}
	byName := map[string]cloudflare.Record{}
	for _, r := range cf.Records("zcom") {
		byName[r.Name] = r
	}
	if rec, ok := byName["a.example.com"]; !ok || rec.Content != "tun.cfargotunnel.com" || !rec.Proxied {
		t.Errorf("a.example.com after rollback = %+v (present=%v), want unchanged record preserved", rec, ok)
	}
	if rec, ok := byName["b.example.com"]; !ok || rec.Content != "old.cfargotunnel.com" || rec.Proxied {
		t.Errorf("b.example.com after rollback = %+v (present=%v), want previous record restored", rec, ok)
	}
	if rec, ok := byName["c.example.com"]; ok {
		t.Errorf("c.example.com remained after rollback: %+v, want newly created record removed", rec)
	}
	if rec, ok := byName["d.example.com"]; !ok || rec.Comment != "hand-made" {
		t.Errorf("d.example.com foreign record changed: %+v (present=%v)", rec, ok)
	}
	for _, call := range cf.Calls() {
		if call == "PATCH /zones/zbase/dns_records/rec1" || call == "PATCH /zones/zcom/dns_records/rec2" {
			t.Errorf("unchanged record was patched unnecessarily: %s", call)
		}
	}
}

func TestRemoveDomainRollbackDoesNotFabricateMissingRecordRealDNS(t *testing.T) {
	ctx := context.Background()

	t.Run("failed lookup without existing record does not create one on rollback", func(t *testing.T) {
		w, cf := newRealDNSWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["ghost.example.com"]' WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "ghost.example.com"}})
		cf.FailCall("GET /zones/zcom/dns_records", "temporary read error")

		_, err := w.mgr.RemoveDomain(ctx, 1, "ghost.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("RemoveDomain err = %v, want Failed", err)
		}
		if strings.Contains(err.Error(), "rollback failed") {
			t.Errorf("RemoveDomain reported false rollback failure when no record was deleted: %v", err)
		}
		if len(cf.Records("zcom")) != 0 {
			t.Errorf("rollback fabricated records: %+v", cf.Records("zcom"))
		}
		for _, call := range cf.Calls() {
			if strings.HasPrefix(call, "POST /zones/zcom/dns_records") {
				t.Errorf("rollback attempted POST for a record Houston never deleted: %s", call)
			}
		}
	})

	t.Run("failed delete of existing record restores captured record without EnsureDomain", func(t *testing.T) {
		w, cf := newRealDNSWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["live.example.com"]' WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "live.example.com"}})
		cf.Record("zcom", cloudflare.Record{
			Type:    "CNAME",
			Name:    "live.example.com",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:shop",
		})
		cf.FailCall("DELETE /zones/zcom/dns_records/rec1", "timed out")

		_, err := w.mgr.RemoveDomain(ctx, 1, "live.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("RemoveDomain err = %v, want Failed", err)
		}
		if strings.Contains(err.Error(), "rollback failed") {
			t.Errorf("rollback failed unexpectedly: %v", err)
		}
		recs := cf.Records("zcom")
		if len(recs) != 1 || recs[0].Name != "live.example.com" || recs[0].Content != "tun.cfargotunnel.com" {
			t.Errorf("live.example.com after rollback = %+v", recs)
		}
	})

	t.Run("failed delete that actually removed record on server recreates captured record", func(t *testing.T) {
		w, cf := newRealDNSWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["gone.example.com"]' WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "gone.example.com"}})
		cf.Record("zcom", cloudflare.Record{
			Type:    "CNAME",
			Name:    "gone.example.com",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:shop",
		})
		proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			req, _ := http.NewRequestWithContext(r.Context(), r.Method, cf.URL+r.URL.RequestURI(), r.Body)
			req.Header = r.Header.Clone()
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				http.Error(rw, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			var body bytes.Buffer
			_, _ = body.ReadFrom(resp.Body)
			if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/dns_records/") {
				rw.WriteHeader(http.StatusGatewayTimeout)
				_, _ = rw.Write([]byte(`{"success":false,"errors":[{"code":1000,"message":"gateway timeout"}]}`))
				return
			}
			for k, vals := range resp.Header {
				for _, v := range vals {
					rw.Header().Add(k, v)
				}
			}
			rw.WriteHeader(resp.StatusCode)
			_, _ = rw.Write(body.Bytes())
		}))
		t.Cleanup(proxy.Close)
		w.mgr.Cloudflare = proxy.URL

		_, err := w.mgr.RemoveDomain(ctx, 1, "gone.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("RemoveDomain err = %v, want Failed", err)
		}
		if strings.Contains(err.Error(), "rollback failed") {
			t.Errorf("rollback failed unexpectedly: %v", err)
		}
		recs := cf.Records("zcom")
		if len(recs) != 1 || recs[0].Name != "gone.example.com" || recs[0].Content != "tun.cfargotunnel.com" || !recs[0].Proxied || recs[0].Comment != "managed-by:houston project:shop" {
			t.Errorf("gone.example.com not restored after timed-out delete: %+v", recs)
		}
	})
}

func TestLeaseClockReadAfterWaitingOnMutationMu(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.markServed(1)
	w.exec(`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES (2, 'blog', 'web', '["web"]', '[]', '{}', '/up', 3000)`)
	w.markServed(2)
	w.docker.state = proxyStateJSON(map[string][]string{
		"shop-web": {"shop.svnmns.com"},
		"blog-web": {"blog.svnmns.com"},
	})

	var mu sync.Mutex
	cur := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	w.mgr.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var secondExpiry time.Time
	w.prov.onEnsure = func(domain string) {
		if domain == "one.example.com" {
			close(firstEntered)
			<-releaseFirst
			mu.Lock()
			cur = cur.Add(3 * time.Minute)
			mu.Unlock()
			return
		}
		if domain == "two.example.com" {
			var exp sql.NullTime
			w.db.Read.QueryRow(`SELECT domain_lease_expires_at FROM projects WHERE id = 2`).Scan(&exp)
			secondExpiry = exp.Time
		}
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Go(func() {
		_, errs[0] = w.mgr.AddDomain(ctx, 1, "one.example.com")
	})
	<-firstEntered
	wg.Go(func() {
		_, errs[1] = w.mgr.AddDomain(ctx, 2, "two.example.com")
	})
	time.Sleep(25 * time.Millisecond)
	close(releaseFirst)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("errs = %v", errs)
	}
	wantExpiry := time.Date(2026, 12, 26, 12, 3, 0, 0, time.UTC).Add(models.DomainLeaseTTL)
	if !secondExpiry.Equal(wantExpiry) {
		t.Errorf("second project lease expiry = %v, want %v (read after acquiring mutationMu)", secondExpiry, wantExpiry)
	}
}

func TestPointFirstServeSkipsCopyBeforeHandover(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.exec(`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES (2, 'store', 'web', '["web"]', '["shop.example.com"]', '{}', '/up', 3000)`)
	w.exec(`INSERT INTO deploys (id, project_id, number, kind, status, sha, ref, heartbeat_at, switched_at) VALUES (2, 2, 1, 'copy', 'in_flight', 'bbb', 'main', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`)
	w.exec(`INSERT INTO project_copies (id, project_id, from_project_id, deploy_id, from_name, to_name, sha, requested_by, status) VALUES (1, 2, 1, 2, 'shop', 'store', 'bbb', 'admin', 'running')`)

	if err := w.mgr.PointFirstServe(ctx, w.inst(), w.project(2)); err != nil {
		t.Fatalf("PointFirstServe = %v", err)
	}
	if len(w.prov.ensured) != 0 {
		t.Errorf("PointFirstServe ensured domains on pre-handover copy: %v", w.prov.ensured)
	}
	if w.project(2).DnsInitialized {
		t.Errorf("PointFirstServe marked pre-handover copy dns_initialized=true")
	}
}

func TestDomainMutationRefusedWhileServerUpdateRunning(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	w := newWorld(t, "per_host")
	w.exec(`INSERT INTO server_updates (to_version, from_version, started_at, status) VALUES ('v0.5.1', 'v0.5.0', ?, 'running')`, now)

	_, err := w.mgr.AddDomain(ctx, 1, "shop.example.com")
	var busy domains.Busy
	if !errors.As(err, &busy) || !strings.Contains(busy.Msg, "updating") {
		t.Fatalf("AddDomain during server update = %v, want Busy", err)
	}
}

func TestSetCloudflareAutoConfigPreservesNotLiveDefaultSubdomain(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.markServed(1)
	w.exec(`UPDATE projects SET domains = '[]', default_subdomain = 1, cloudflare_auto_config = 0, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE id = 1`)

	updated, err := w.mgr.SetCloudflareAutoConfig(ctx, 1, true)
	if err != nil {
		t.Fatalf("SetCloudflareAutoConfig = %v", err)
	}
	if len(w.prov.ensured) != 0 {
		t.Errorf("SetCloudflareAutoConfig ensured NOT LIVE default host: %v", w.prov.ensured)
	}
	if st := updated.DomainStates.V["shop.svnmns.com"]; st.State != models.DomainStateNotLive {
		t.Errorf("NOT LIVE state lost after auto-config toggle: %+v", updated.DomainStates.V)
	}
}

func TestPointFirstServeClearsNotLiveWhenAutoConfigOffOrDisconnected(t *testing.T) {
	ctx := context.Background()

	t.Run("auto-config off clears NOT LIVE and marks initialized", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.exec(`UPDATE projects SET domains = '[]', default_subdomain = 1, cloudflare_auto_config = 0, dns_initialized = 0, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE id = 1`)
		if err := w.mgr.PointFirstServe(ctx, w.inst(), w.project(1)); err != nil {
			t.Fatalf("PointFirstServe = %v", err)
		}
		got := w.project(1)
		if !got.DnsInitialized {
			t.Error("DnsInitialized = false, want true")
		}
		if _, has := got.DomainStates.V["shop.svnmns.com"]; has {
			t.Errorf("NOT LIVE state stuck after first GO with auto-config off: %+v", got.DomainStates.V)
		}
	})

	t.Run("disconnected Cloudflare clears NOT LIVE without marking initialized", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.prov.configured = false
		w.exec(`UPDATE projects SET domains = '[]', default_subdomain = 1, cloudflare_auto_config = 1, dns_initialized = 0, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE id = 1`)
		if err := w.mgr.PointFirstServe(ctx, w.inst(), w.project(1)); err != nil {
			t.Fatalf("PointFirstServe = %v", err)
		}
		got := w.project(1)
		if got.DnsInitialized {
			t.Error("DnsInitialized = true while Cloudflare disconnected, want false")
		}
		if _, has := got.DomainStates.V["shop.svnmns.com"]; has {
			t.Errorf("NOT LIVE state stuck after first GO with disconnected Cloudflare: %+v", got.DomainStates.V)
		}
	})
}

func TestNotLiveDefaultExcludedFromLiveDomainUpdates(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.markServed(1)
	w.exec(`UPDATE projects SET domains = '[]', default_subdomain = 1, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE id = 1`)
	w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.houston-copy.invalid"}})

	var deployed [][]string
	w.docker.onHosts = func(hosts []string) {
		deployed = append(deployed, slices.Clone(hosts))
	}

	added, err := w.mgr.AddDomain(ctx, 1, "custom.example.com")
	if err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if len(deployed) != 1 || !slices.Equal(deployed[0], []string{"custom.example.com"}) {
		t.Errorf("kamal-proxy hosts after AddDomain = %v, want [[custom.example.com]] (excluding NOT LIVE default)", deployed)
	}
	if st := added.DomainStates.V["shop.svnmns.com"]; st.State != models.DomainStateNotLive {
		t.Errorf("shop.svnmns.com state = %+v, want NOT LIVE", st)
	}

	w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"custom.example.com"}})
	removed, err := w.mgr.RemoveDomain(ctx, 1, "custom.example.com")
	if err != nil {
		t.Fatalf("RemoveDomain: %v", err)
	}
	if len(deployed) != 2 || !slices.Equal(deployed[1], []string{"shop.svnmns.com"}) {
		t.Errorf("kamal-proxy hosts after RemoveDomain = %v, want default [shop.svnmns.com]", deployed)
	}
	if _, has := removed.DomainStates.V["shop.svnmns.com"]; has {
		t.Errorf("shop.svnmns.com state after RemoveDomain = %+v, want NOT LIVE cleared", removed.DomainStates.V)
	}
	if !slices.Contains(w.prov.ensured, "shop.svnmns.com") {
		t.Errorf("ensured = %v, want shop.svnmns.com ensured before activating default", w.prov.ensured)
	}
}

func TestRemoveLastCustomDomainActivatesNotLiveDefaultRollback(t *testing.T) {
	ctx := context.Background()

	t.Run("EnsureDomain failure aborts removal and keeps custom domain live", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["custom.example.com"]', default_subdomain = 1, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"},"custom.example.com":{"state":"DNS OK"}}' WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"custom.example.com"}})
		w.prov.ensure["shop.svnmns.com"] = dns.PointResult{State: models.DomainState{State: "CAN'T CHECK", Reason: "cf down"}}

		_, err := w.mgr.RemoveDomain(ctx, 1, "custom.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("RemoveDomain err = %v, want Failed", err)
		}
		if len(w.docker.calls) != 0 {
			t.Errorf("docker called despite default EnsureDomain failure: %v", w.docker.calls)
		}
		got := w.project(1)
		if !slices.Equal(got.Domains.V, []string{"custom.example.com"}) || got.DomainStates.V["shop.svnmns.com"].State != models.DomainStateNotLive {
			t.Errorf("project mutated on failure: domains=%v states=%+v", got.Domains.V, got.DomainStates.V)
		}
	})

	t.Run("custom DNS removal failure rolls back newly created default DNS and NOT LIVE state", func(t *testing.T) {
		w := newWorld(t, "per_host")
		w.markServed(1)
		w.exec(`UPDATE projects SET domains = '["custom.example.com"]', default_subdomain = 1, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"},"custom.example.com":{"state":"DNS OK"}}' WHERE id = 1`)
		w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"custom.example.com"}})
		w.prov.removeErr["custom.example.com"] = errors.New("delete timed out")

		_, err := w.mgr.RemoveDomain(ctx, 1, "custom.example.com")
		if !errors.As(err, new(domains.Failed)) {
			t.Fatalf("RemoveDomain err = %v, want Failed", err)
		}
		if !slices.Contains(w.prov.removed, "shop.svnmns.com") {
			t.Errorf("rollback did not remove newly created shop.svnmns.com record: removed=%v", w.prov.removed)
		}
		got := w.project(1)
		if !slices.Equal(got.Domains.V, []string{"custom.example.com"}) || got.DomainStates.V["shop.svnmns.com"].State != models.DomainStateNotLive {
			t.Errorf("project not rolled back: domains=%v states=%+v", got.Domains.V, got.DomainStates.V)
		}
	})
}

func TestStaleNotLiveDefaultPreservedWhenAlreadyLiveInProxy(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.markServed(1)
	w.exec(`UPDATE projects SET domains = '[]', default_subdomain = 1, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE id = 1`)
	w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com"}})

	var deployed [][]string
	w.docker.onHosts = func(hosts []string) {
		deployed = append(deployed, slices.Clone(hosts))
	}

	if _, err := w.mgr.AddDomain(ctx, 1, "custom.example.com"); err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if len(deployed) != 1 || !slices.Equal(deployed[0], []string{"shop.svnmns.com", "custom.example.com"}) {
		t.Errorf("AddDomain dropped live default from kamal-proxy: got %v, want [[shop.svnmns.com custom.example.com]]", deployed)
	}

	w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "custom.example.com"}})
	if _, err := w.mgr.AddDomain(ctx, 1, "extra.example.com"); err != nil {
		t.Fatalf("AddDomain extra: %v", err)
	}
	w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "custom.example.com", "extra.example.com"}})
	if _, err := w.mgr.RemoveDomain(ctx, 1, "extra.example.com"); err != nil {
		t.Fatalf("RemoveDomain extra: %v", err)
	}
	if got := deployed[len(deployed)-1]; !slices.Equal(got, []string{"shop.svnmns.com", "custom.example.com"}) {
		t.Errorf("RemoveDomain dropped live default from kamal-proxy: got %v, want [shop.svnmns.com custom.example.com]", got)
	}

	w.docker.state = proxyStateJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "custom.example.com"}})
	if _, err := w.mgr.SetDefaultSubdomain(ctx, 1, false); err != nil {
		t.Fatalf("SetDefaultSubdomain(false): %v", err)
	}
	if got := deployed[len(deployed)-1]; !slices.Equal(got, []string{"custom.example.com"}) {
		t.Errorf("SetDefaultSubdomain(false) kept default in kamal-proxy: got %v, want [custom.example.com]", got)
	}
}

func TestActivateNotLiveDefaultKeepsNotLiveOnTransientFailure(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "per_host")
	w.markServed(1)
	w.exec(`UPDATE projects SET domains = '[]', default_subdomain = 1, dns_initialized = 1, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE id = 1`)
	w.prov.ensure["shop.svnmns.com"] = dns.PointResult{State: models.DomainState{State: "CAN'T CHECK", Reason: "upstream timeout"}}

	if err := w.mgr.ActivateNotLiveDefault(ctx, w.inst(), w.project(1)); err == nil {
		t.Fatal("ActivateNotLiveDefault returned nil on CAN'T CHECK")
	}
	if st := w.project(1).DomainStates.V["shop.svnmns.com"]; st.State != models.DomainStateNotLive {
		t.Fatalf("state after transient failure = %+v, want NOT LIVE preserved for retry", st)
	}

	w.prov.ensure["shop.svnmns.com"] = dns.PointResult{State: models.DomainState{State: "DNS OK"}, Action: dns.PointCreated}
	if err := w.mgr.ActivateNotLiveDefault(ctx, w.inst(), w.project(1)); err != nil {
		t.Fatalf("retry ActivateNotLiveDefault = %v", err)
	}
	if _, has := w.project(1).DomainStates.V["shop.svnmns.com"]; has {
		t.Errorf("NOT LIVE not cleared after retry succeeded: %+v", w.project(1).DomainStates.V)
	}
}
