package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/api"
	"github.com/scttymn/houston/mission_control/app/models"
)

func report(h http.Handler, id int64, token, body string) *httptest.ResponseRecorder {
	return post(h, "PATCH", fmt.Sprintf("/api/deploys/%d", id), body, http.Header{"X-Houston-Deploy-Token": {token}})
}

func next(messages <-chan string) string {
	select {
	case m := <-messages:
		return m
	case <-time.After(2 * time.Second):
		return ""
	}
}

func TestReport(t *testing.T) {
	a, h := synced(t)
	board, stopBoard := a.Live.Listen(api.FlightBoard)
	defer stopBoard()
	s := start(t, h, "shop")
	if m := next(board); !strings.Contains(m, `action="refresh"`) {
		t.Errorf("the board after a start: %q", m)
	}
	page, stopPage := a.Live.Listen(fmt.Sprintf("deploy:%d", s.ID))
	defer stopPage()

	is(t, report(h, s.ID, s.Token, `{"step":"Build","log":"<b>built</b>\n"}`), 200, `{"number":1,"status":"in_flight"}`)
	if m := next(page); !strings.HasPrefix(m, `<turbo-stream action="append" target="deploy_log"><template>&lt;b&gt;built&lt;/b&gt;`+"\n"+`</template></turbo-stream>`) ||
		!strings.Contains(m, `<turbo-stream action="replace" target="deploy_status"><template><div id="deploy_status"`) ||
		!strings.Contains(m, `<li data-step="Build" data-state="current">`) {
		t.Errorf("the page got %q", m)
	}
	if m := next(board); !strings.Contains(m, `action="refresh"`) {
		t.Errorf("the board after a step: %q", m)
	}
	d := deployRow(t, a, s.ID)
	if d.Step != "Build" || d.Log != "<b>built</b>\n" || d.FinishedAt.Valid {
		t.Errorf("row %+v", d)
	}

	is(t, report(h, s.ID, s.Token, `{"log":"more\n"}`), 200, `{"number":1,"status":"in_flight"}`)
	if m := next(page); m != `<turbo-stream action="append" target="deploy_log"><template>more`+"\n"+`</template></turbo-stream>` {
		t.Errorf("the page got %q", m)
	}
	is(t, report(h, s.ID, s.Token, `{"status":"no_go","error":"the health check failed"}`), 200, `{"number":1,"status":"no_go"}`)
	if m := next(page); !strings.Contains(m, `<div class="notice notice--nogo"><span class="mono">NO-GO</span><span class="notice__text">the health check failed</span></div>`) ||
		!strings.Contains(m, `data-state="failed"`) {
		t.Errorf("the page got %q", m)
	}
	if d := deployRow(t, a, s.ID); d.Log != "<b>built</b>\nmore\n" || !d.FinishedAt.Valid || d.Error != "the health check failed" {
		t.Errorf("finished %+v", d)
	}
	is(t, report(h, s.ID, s.Token, `{"log":"late"}`), 409, `{"error":"deploy #1 is no longer in flight (the health check failed); it was finished or taken over"}`)

	second := start(t, h, "shop")
	report(h, second.ID, second.Token, `{"status":"go"}`)
	is(t, report(h, second.ID, second.Token, `{"step":"x"}`), 409, `{"error":"deploy #2 is no longer in flight (go); it was finished or taken over"}`)
	is(t, report(h, second.ID, s.Token, `{"step":"x"}`), 403, `{"error":"that token isn't this deploy's"}`)
	is(t, report(h, 999, s.Token, `{"step":"x"}`), 404, `{"error":"no such deploy"}`)
}

func TestReportRefuses(t *testing.T) {
	_, h := synced(t)
	s := start(t, h, "shop")
	for body, msg := range map[string]string{
		`{"status":"done"}`:                             "status must be go, no_go or hold",
		`{"status":null}`:                               "status must be go, no_go or hold",
		`{"status":"hold"}`:                             "hold comes with proposed_name, and proposed_name only with hold",
		`{"proposed_name":"shop-2"}`:                    "hold comes with proposed_name, and proposed_name only with hold",
		`{"status":"go","proposed_name":"shop-2"}`:      "hold comes with proposed_name, and proposed_name only with hold",
		`{"status":"hold","proposed_name":"Shop 2"}`:    "proposed_name must be a project name (a DNS label)",
		`{"step":"` + strings.Repeat("s", 101) + `"}`:   "step must be at most 100 characters",
		`{"step":7}`:                                    "step must be at most 100 characters",
		`{"error":"` + strings.Repeat("e", 1001) + `"}`: "error must be at most 1000 characters",
		`{"log":["a"]}`:                                 "log must be text",
	} {
		is(t, report(h, s.ID, s.Token, body), 422, `{"error":`+jsonString(msg)+`}`)
	}
	is(t, report(h, s.ID, s.Token, `{"status":"hold","proposed_name":"shop-2"}`), 200, `{"number":1,"status":"hold"}`)

	t2 := start(t, h, "shop")
	is(t, report(h, t2.ID, t2.Token, `{"log":"`+strings.Repeat("l", 256<<10+1)+`"}`), 413, `{"error":"a log chunk can be at most 256 KiB"}`)
	is(t, report(h, t2.ID, t2.Token, `{"log":"`+strings.Repeat("l", 256<<10)+`","error":"`+strings.Repeat("e", 5<<10)+`"}`), 413,
		`{"error":"the request is larger than 260 KiB"}`)
}

func TestReportCapsTheLog(t *testing.T) {
	a, h := synced(t)
	s := start(t, h, "shop")
	exec(t, a, `UPDATE deploys SET log = ? WHERE id = ?`, strings.Repeat("x", 4<<20-4), s.ID)
	report(h, s.ID, s.Token, `{"log":"aéé"}`)
	is(t, report(h, s.ID, s.Token, `{"log":"dropped"}`), 200, `{"number":1,"status":"in_flight"}`)
	d := deployRow(t, a, s.ID)
	if tail := d.Log[4<<20-4:]; tail != "aé\n[log truncated: Houston keeps the first 4 MiB of a deploy's log]\n" {
		t.Errorf("the log ends %q", tail)
	}
}

func TestReportRestoreSwitch(t *testing.T) {
	a, h := synced(t)
	id := deploy(t, a, "shop", 2, "restore", "in_flight", 2, sha1, "rt", 0)
	exec(t, a, `UPDATE deploys SET sync_payload = ? WHERE id = ?`, payload(map[string]any{"variables": []any{}, "port": 4000}), id)
	var port, generation int
	project := func() {
		a.DB.Read.QueryRow(`SELECT port, data_generation FROM projects WHERE name = 'shop'`).Scan(&port, &generation)
	}

	report(h, id, "rt", `{"step":"Safety snapshot"}`)
	if project(); generation != 1 || deployRow(t, a, id).SwitchedAt.Valid {
		t.Errorf("before the switch: generation %d", generation)
	}
	is(t, report(h, id, "rt", `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
	if project(); generation != 2 || port != 4000 || !deployRow(t, a, id).SwitchedAt.Valid {
		t.Errorf("at the switch: generation %d, port %d", generation, port)
	}
	if got := hosts(t, a, "shop"); got != "shop shop-db-g2" {
		t.Errorf("hosts %q", got)
	}
	exec(t, a, `UPDATE projects SET port = 5000`)
	report(h, id, "rt", `{"status":"go"}`)
	if project(); port != 5000 {
		t.Error("the kept compose.yml was applied again")
	}

	lost := deploy(t, a, "shop", 3, "restore", "in_flight", 3, sha1, "lost", 0)
	report(h, lost, "lost", `{"status":"go"}`)
	if project(); generation != 3 || !deployRow(t, a, lost).SwitchedAt.Valid {
		t.Errorf("a GO without its switch: generation %d", generation)
	}
}

func TestReportDeploySwitch(t *testing.T) {
	a, h := synced(t)
	s := start(t, h, "shop")
	var generation int
	project := func() {
		a.DB.Read.QueryRow(`SELECT data_generation FROM projects WHERE name = 'shop'`).Scan(&generation)
	}
	project()
	wantGen := generation

	is(t, report(h, s.ID, s.Token, `{"step":"Clean up"}`), 200, `{"number":1,"status":"in_flight"}`)
	if d := deployRow(t, a, s.ID); !d.SwitchedAt.Valid {
		t.Error("Clean up left switched_at empty")
	}
	report(h, s.ID, s.Token, `{"status":"go"}`)
	if project(); generation != wantGen {
		t.Errorf("a deploy moved the generation to %d", generation)
	}

	lost := start(t, h, "shop")
	report(h, lost.ID, lost.Token, `{"status":"go"}`)
	if d := deployRow(t, a, lost.ID); !d.SwitchedAt.Valid {
		t.Error("GO left switched_at empty")
	}
	if project(); generation != wantGen {
		t.Errorf("a deploy GO moved the generation to %d", generation)
	}
}

func TestReportFirstGoPointsDNS(t *testing.T) {
	a, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}}), nil)
	failed := start(t, h, "shop")
	report(h, failed.ID, failed.Token, `{"status":"no_go"}`)
	if len(f.Calls()) != 0 {
		t.Errorf("a NO-GO pointed names: %v", f.Calls())
	}
	s := start(t, h, "shop")
	report(h, s.ID, s.Token, `{"status":"go"}`)
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != "shop.svnmns.com | shop.example.com" {
		t.Errorf("records %s", got)
	}
	var states string
	a.DB.Read.QueryRow(`SELECT domain_states FROM projects`).Scan(&states)
	if states != `{"shop.example.com":{"state":"DNS OK","reason":null}}` {
		t.Errorf("states %s", states)
	}
	calls := len(f.Calls())
	second := start(t, h, "shop")
	report(h, second.ID, second.Token, `{"status":"go"}`)
	if len(f.Calls()) != calls {
		t.Errorf("a second GO asked Cloudflare: %v", f.Calls()[calls:])
	}
}

func TestReportFirstGoRespectsDomainSettingsAndRestoreLeavesDomainsAlone(t *testing.T) {
	a, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}}), nil)
	exec(t, a, `UPDATE projects SET cloudflare_auto_config = 0, domain_states = '{"shop.example.com":{"state":"MANUAL","reason":"off"}}' WHERE name = 'shop'`)
	s := start(t, h, "shop")
	report(h, s.ID, s.Token, `{"status":"go"}`)
	if len(f.Calls()) != 0 {
		t.Errorf("first GO with auto-config off called Cloudflare: %v", f.Calls())
	}

	post(h, "POST", "/api/projects/sync", payload(map[string]any{"name": "blog", "services": []string{"web"}, "variables": []any{}, "domains": []string{"blog.example.com"}, "default_subdomain": false}), nil)
	b := start(t, h, "blog")
	report(h, b.ID, b.Token, `{"status":"go"}`)
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != " | blog.example.com" {
		t.Errorf("default_subdomain=false first GO records = %q", got)
	}

	beforeCalls := len(f.Calls())
	restore := deploy(t, a, "blog", 2, "restore", "in_flight", 2, sha1, "rt", 0)
	exec(t, a, `UPDATE deploys SET sync_payload = ? WHERE id = ?`, payload(map[string]any{"name": "blog", "services": []string{"web"}, "variables": []any{}, "domains": []string{"old.example.com"}}), restore)
	report(h, restore, "rt", `{"step":"Clean up"}`)
	if len(f.Calls()) != beforeCalls {
		t.Errorf("restore switch called Cloudflare: %v", f.Calls()[beforeCalls:])
	}
	var savedDomains string
	a.DB.Read.QueryRow(`SELECT domains FROM projects WHERE name = 'blog'`).Scan(&savedDomains)
	if savedDomains != `["blog.example.com"]` {
		t.Errorf("restore switch changed domains: %s", savedDomains)
	}
}

func TestReportFirstGoRetriesAfterTransientFailure(t *testing.T) {
	a, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}}), nil)
	f.Fail("upstream 503")
	s := start(t, h, "shop")
	report(h, s.ID, s.Token, `{"status":"go"}`)

	var initialized bool
	a.DB.Read.QueryRow(`SELECT dns_initialized FROM projects WHERE name = 'shop'`).Scan(&initialized)
	if initialized {
		t.Fatal("dns_initialized became 1 despite transient Cloudflare failure")
	}
	pending, err := a.Jobs.Pending(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Name != "init_project_dns" {
		t.Fatalf("pending jobs = %+v, want init_project_dns enqueued", pending)
	}

	f.Fail("")
	if err := a.Jobs.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.DB.Read.QueryRow(`SELECT dns_initialized FROM projects WHERE name = 'shop'`).Scan(&initialized)
	if !initialized {
		t.Fatal("dns_initialized stayed 0 after retry succeeded")
	}
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != "shop.svnmns.com | shop.example.com" {
		t.Errorf("records after retry = %q", got)
	}

	calls := len(f.Calls())
	second := start(t, h, "shop")
	report(h, second.ID, second.Token, `{"status":"go"}`)
	if len(f.Calls()) != calls {
		t.Errorf("second GO after initialization called Cloudflare: %v", f.Calls()[calls:])
	}
}

func TestAbandonMarkedGoInitializesDNS(t *testing.T) {
	t.Run("StartDeploy abandons switched deploy as go", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}}), nil)
		first := start(t, h, "shop")
		report(h, first.ID, first.Token, `{"step":"Clean up"}`)
		exec(t, a, `UPDATE deploys SET heartbeat_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute), first.ID)

		start(t, h, "shop")
		pending, err := a.Jobs.Pending(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 1 || pending[0].Name != "init_project_dns" {
			t.Fatalf("pending jobs = %+v, want init_project_dns", pending)
		}
		if err := a.Jobs.Drain(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != "shop.svnmns.com | shop.example.com" {
			t.Errorf("records = %q", got)
		}
		var initialized bool
		a.DB.Read.QueryRow(`SELECT dns_initialized FROM projects WHERE name = 'shop'`).Scan(&initialized)
		if !initialized {
			t.Error("dns_initialized = false after abandon-go job")
		}
	})

	t.Run("Claim abandons switched deploy as go", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}}), nil)
		first := start(t, h, "shop")
		report(h, first.ID, first.Token, `{"step":"Clean up"}`)
		exec(t, a, `UPDATE deploys SET heartbeat_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute), first.ID)

		if w := claim(h, `{"runner":"houston-runner-1","wait":0}`); w.Code != 204 {
			t.Fatalf("claim = %d %s", w.Code, w.Body.String())
		}
		pending, err := a.Jobs.Pending(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 1 || pending[0].Name != "init_project_dns" {
			t.Fatalf("pending jobs = %+v, want init_project_dns", pending)
		}
		if err := a.Jobs.Drain(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != "shop.svnmns.com | shop.example.com" {
			t.Errorf("records = %q", got)
		}
	})
}

func TestReportGoActivatesNotLiveFallbackDefaultSubdomain(t *testing.T) {
	a, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "domains": []string{"shop.example.com"}, "default_subdomain": false}), nil)
	first := start(t, h, "shop")
	report(h, first.ID, first.Token, `{"status":"go"}`)
	if got := names(f.Records("zbase")); got != "" {
		t.Fatalf("first GO pointed disabled default subdomain: %q", got)
	}

	exec(t, a, `UPDATE projects SET domains = '[]', default_subdomain = 1, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE name = 'shop'`)
	second := start(t, h, "shop")
	report(h, second.ID, second.Token, `{"status":"go"}`)

	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Errorf("zbase records after GO deploy of NOT LIVE default = %q, want shop.svnmns.com", got)
	}
	p, err := models.New(a.DB.Read).ProjectByName(t.Context(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	if _, has := p.DomainStates.V["shop.svnmns.com"]; has {
		t.Errorf("NOT LIVE state not cleared after GO deploy: %+v", p.DomainStates.V)
	}
}

func TestReportGoRetriesNotLiveActivationWhenLeased(t *testing.T) {
	a, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "domains": []string{"shop.example.com"}, "default_subdomain": false}), nil)
	first := start(t, h, "shop")
	report(h, first.ID, first.Token, `{"status":"go"}`)

	exec(t, a, `UPDATE projects SET domains = '[]', default_subdomain = 1, dns_initialized = 1, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE name = 'shop'`)
	second := start(t, h, "shop")

	p, err := models.New(a.DB.Read).ProjectByName(t.Context(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	var lease models.DomainLease
	if err := a.DB.Tx(t.Context(), func(tx *db.Tx) error {
		var ok bool
		var err error
		lease, ok, err = models.AcquireDomainLease(t.Context(), models.New(tx), p.ID, time.Now())
		if err != nil || !ok {
			t.Fatalf("acquire lease = %v, %v", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	report(h, second.ID, second.Token, `{"status":"go"}`)
	pending, err := a.Jobs.Pending(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Name != "init_project_dns" {
		t.Fatalf("pending jobs = %+v, want init_project_dns enqueued for leased NOT LIVE activation", pending)
	}

	_ = models.ReleaseDomainLease(a.DB, lease)
	if err := a.Jobs.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Errorf("zbase records after retry = %q, want shop.svnmns.com", got)
	}
	p, err = models.New(a.DB.Read).ProjectByName(t.Context(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	if _, has := p.DomainStates.V["shop.svnmns.com"]; has {
		t.Errorf("NOT LIVE state not cleared after retry job: %+v", p.DomainStates.V)
	}
}

func TestAbandonedGoActivatesNotLiveDefaultSubdomain(t *testing.T) {
	a, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "domains": []string{"shop.example.com"}, "default_subdomain": false}), nil)
	first := start(t, h, "shop")
	report(h, first.ID, first.Token, `{"status":"go"}`)

	exec(t, a, `UPDATE projects SET domains = '[]', default_subdomain = 1, dns_initialized = 1, domain_states = '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}' WHERE name = 'shop'`)
	second := start(t, h, "shop")
	report(h, second.ID, second.Token, `{"step":"Clean up"}`)
	exec(t, a, `UPDATE deploys SET heartbeat_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute), second.ID)

	if w := claim(h, `{"runner":"houston-runner-1","wait":0}`); w.Code != 204 {
		t.Fatalf("claim = %d %s", w.Code, w.Body.String())
	}
	pending, err := a.Jobs.Pending(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Name != "init_project_dns" {
		t.Fatalf("pending jobs = %+v, want init_project_dns enqueued for abandoned GO", pending)
	}
	if err := a.Jobs.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Errorf("zbase records after abandoned GO = %q, want shop.svnmns.com", got)
	}
	p, err := models.New(a.DB.Read).ProjectByName(t.Context(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	if _, has := p.DomainStates.V["shop.svnmns.com"]; has {
		t.Errorf("NOT LIVE state not cleared after abandoned GO: %+v", p.DomainStates.V)
	}
}
