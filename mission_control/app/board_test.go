package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/gantry/crypt"

	"github.com/scttymn/houston/mission_control/app"
	"github.com/scttymn/houston/mission_control/app/services/systemstatus"
)

func must(t *testing.T, a *app.App, q string, args ...any) {
	t.Helper()
	if _, err := a.DB.Write.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func contains(t *testing.T, page string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(page, want) {
			t.Errorf("no %s in\n%s", want, page)
		}
	}
}

func signedIn(t *testing.T) (*app.App, *browser) {
	t.Helper()
	a, b := admin(t)
	b.signIn("one@example.com", password)
	return a, b
}

func reachable(t *testing.T, a *app.App) {
	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, a.Identity) }))
	t.Cleanup(ping.Close)
	a.SystemStatus.PingURL = func(string) string { return ping.URL }
}

const resourceStreamSource = `<gantry-turbo-stream-source src="/ws/resources" terminal-codes=""></gantry-turbo-stream-source>`

func TestFlightBoardEmpty(t *testing.T) {
	a, b := signedIn(t)
	reachable(t, a)
	must(t, a, `INSERT INTO installations (id, base_domain, dns_mode, time_zone, cloudflare_connected_at) VALUES (1, 'svnmns.com', 'tunnel', 'America/Denver', CURRENT_TIMESTAMP)`)
	must(t, a, `INSERT INTO storage_locations (name, kind, is_default, acknowledged_at) VALUES ('nas', 'nfs', TRUE, CURRENT_TIMESTAMP)`)
	page := b.do("GET", "/", nil).Body.String()
	contains(t, page, "<title>Projects · Mission Control</title>", `<meta name="turbo-refresh-method" content="morph">`,
		`<turbo-stream-source src="/live?s=`, resourceStreamSource,
		`<main class="page board">`,
		"FLIGHT BOARD · SVNMNS.COM · DEV", "Nothing on the pad yet",
		`<span><span>Tunnel houston-svnmns</span><small>Can&#39;t check: not connected to Cloudflare</small></span>`, `<span class="mono state state--unknown">?</span>`,
		`<span>*.svnmns.com</span><small>New apps get a subdomain automatically</small>`,
		`<span>Backup storage nas</span><small>Default · password saved</small>`,
		`<span class="disp stat__value stat__value--none">—</span>`)
	for _, unwanted := range []string{`data-controller="stats"`, `data-stats-url-value`, `data-stats-every-value`, `data-controller="resources"`, `data-resources-url-value`, `controllers/resources_controller`, `"/resources"`, `<turbo-stream-source src="ws`} {
		if strings.Contains(page, unwanted) {
			t.Errorf("unexpected %s in\n%s", unwanted, page)
		}
	}
	if strings.Contains(page, `class="panel flight"`) {
		t.Errorf("a board:\n%s", page)
	}
}

func TestFlightBoard(t *testing.T) {
	a, b := signedIn(t)
	a.Version = "v0.4.2"
	b.h = a.Handler()
	now := time.Now()
	denver, _ := time.LoadLocation("America/Denver")
	reachable(t, a)
	must(t, a, `INSERT INTO installations (id, base_domain, time_zone, latest_release, cloudflare_connected_at) VALUES (1, 'svnmns.com', 'America/Denver', 'v9.9.9', CURRENT_TIMESTAMP)`)
	must(t, a, `INSERT INTO storage_locations (id, name, kind, is_default, acknowledged_at) VALUES (1, 'nas', 'nfs', TRUE, CURRENT_TIMESTAMP)`)
	must(t, a, `INSERT INTO projects (id, name, app_service, services, domains, domain_states, volumes, health, port, backup_schedule, maintenance_since, details) VALUES
		(1, 'shop', 'web', '["web","db"]', '["shop.example.com"]', '{"shop.example.com":{"state":"DNS PENDING","reason":"nameservers"}}',
			'[{"name":"data","path":"/d"}]', '/', 80, 'daily 03:00', CURRENT_TIMESTAMP, '{"images":{"db":"postgres:17"}}'),
		(2, 'blog', 'web', '["web"]', '[]', '{}', '[]', '/', 80, 'daily 01:00', NULL, '{}'),
		(3, 'wiki', 'web', '["web"]', '[]', '{}', '[]', '/', 80, 'daily 03:00', NULL, '{}'),
		(4, 'cart', 'web', '["web"]', '[]', '{}', '[{"name":"data","path":"/d"}]', '/', 80, 'daily 02:00', NULL, '{}'),
		(5, 'esther', 'web', '["web"]', '[]', '{}', '[]', '/', 80, 'daily 03:00', NULL, '{}')`)
	must(t, a, `INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at, created_at, finished_at) VALUES
		(1, 1, 'go', 'aaaaaaa1', 'refs/heads/main', ?, ?, ?),
		(1, 2, 'in_flight', 'bbbbbbb2', 'refs/heads/main', ?, ?, NULL),
		(2, 1, 'no_go', 'ccccccc3', 'refs/tags/v1', ?, ?, ?)`,
		now, now.Add(-2*time.Hour), now.Add(-2*time.Hour+108*time.Second), now, now.Add(-52*time.Second), now, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	must(t, a, `UPDATE deploys SET step = 'Build' WHERE number = 2`)
	must(t, a, `INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at, finished_at, proposed_name) VALUES
		(2, 0, 'go', 'ddddddd4', 'main', ?, ?, ''), (4, 1, 'go', 'eeeeeee5', 'main', ?, ?, ''), (4, 2, 'hold', 'fffffff6', 'main', ?, ?, 'store'),
		(5, 1, 'no_go', 'aaaaaaa7', 'main', ?, ?, 'other')`, now, now, now, now, now, now, now, now)
	must(t, a, `UPDATE deploys SET error = 'kamal deploy failed' WHERE project_id = 2`)
	must(t, a, `INSERT INTO backup_runs (project_id, location_id, kind, reason, status, bytes, heartbeat_at, finished_at) VALUES
		(1, 1, 'auto', 'schedule', 'go', 1300000, CURRENT_TIMESTAMP, ?), (1, 1, 'auto', 'manual', 'no_go', NULL, CURRENT_TIMESTAMP, NULL)`,
		time.Date(2026, 9, 30, 9, 0, 0, 0, time.UTC))
	must(t, a, `INSERT INTO project_deletions (project_id, name, requested_by, heartbeat_at) VALUES (2, 'blog', 'admin', CURRENT_TIMESTAMP), (3, 'wiki', 'admin', CURRENT_TIMESTAMP)`)
	must(t, a, `INSERT INTO backup_runs (project_id, location_id, kind, reason, status, heartbeat_at) VALUES (4, 1, 'auto', 'manual', 'no_go', CURRENT_TIMESTAMP), (4, 1, 'auto', 'manual', 'go', CURRENT_TIMESTAMP)`)
	page := b.do("GET", "/", nil).Body.String()

	nextBackup := time.Date(now.In(denver).Year(), now.In(denver).Month(), now.In(denver).Day(), 2, 0, 0, 0, denver)
	if !nextBackup.After(now) {
		nextBackup = nextBackup.AddDate(0, 0, 1)
	}
	blogRow := page[strings.Index(page, `data-project="blog"`):strings.Index(page, `data-project="cart"`)]
	cartRow := page[strings.Index(page, `data-project="cart"`):strings.Index(page, `data-project="esther"`)]
	estherRow := page[strings.Index(page, `data-project="esther"`):strings.Index(page, `data-project="shop"`)]
	contains(t, blogRow, `DELETING`)
	contains(t, cartRow, `<small class="mono state state--hold">names store</small>`)
	if strings.Contains(cartRow, "backup NO-GO") || strings.Contains(estherRow, "names other") || strings.Contains(estherRow, "DELETING") {
		t.Errorf("a flag that isn't:\n%s\n%s", cartRow, estherRow)
	}
	contains(t, page,
		resourceStreamSource,
		`<main class="page board">`,
		`<span class="mono eyebrow">NEXT BACKUP</span> <span class="disp stat__value">`+nextBackup.In(denver).Format("15:04 MST")+`</span>`,
		`<a class="mono board__pill" href="/settings#releases">v9.9.9 available</a>`,
		`<span class="mono eyebrow">IN FLIGHT</span> <span class="disp stat__value">1</span>`,
		`<span class="mono eyebrow">NO-GO</span> <span class="disp stat__value">2</span>`,
		`<div class="flight__row flight__row--in-flight" data-project="shop">`,
		`<span class="mono state state-pill state--in-flight"><span class="state-pill__dot"></span>IN FLIGHT</span>`,
		`<small class="field__error">backup NO-GO</small>`, `<small class="mono state state--hold">MAINTENANCE</small>`,
		`<small class="flight__services">db · postgres:17</small>`,
		`<span class="mono">aaaaaaa</span>`, `<small class="mono flight__next">→ bbbbbbb</small>`,
		`class="flight__host host-chip--dns-pending" href="https://shop.example.com"`,
		`<small class="mono domain-state domain-state--dns-pending" title="nameservers">DNS PENDING</small>`,
		`<a class="flight__deploying" href="/projects/shop/deploys/2">Deploying · T+00:52</a>`, `<small>Build</small>`,
		`<span>30 Sep 03:00</span>`, `<small>auto · 1.24 MB</small>`,
		`<div class="flight__row flight__row--no-go" data-project="blog">`, `<small class="">still serving</small>`,
		`<a class="flight__failed" href="/projects/blog/deploys/1">Failed about 3 hours ago</a>`, `<small>ccccccc · kamal deploy failed</small>`,
		`<div class="flight__row flight__row--standby" data-project="wiki">`, `<small class="mono state state--nogo">DELETING</small>`,
		`<span>Never deployed</span>`, `<small class="">main</small>`,
		`<article class="flight-card flight-card--in-flight" data-card="shop">`)

	for _, unwanted := range []string{`data-controller="stats"`, `data-stats-url-value`, `data-stats-every-value`, `data-controller="resources"`, `data-resources-url-value`, `controllers/resources_controller`, `"/resources"`, `<turbo-stream-source src="ws`} {
		if strings.Contains(page, unwanted) {
			t.Errorf("unexpected %s in\n%s", unwanted, page)
		}
	}
	if w := b.do("GET", "/resources", nil); w.Code != http.StatusNotFound {
		t.Errorf("GET /resources = %d, want 404", w.Code)
	}
}

func TestFlightBoardResourceSource(t *testing.T) {
	a, b := signedIn(t)
	a.TunnelHost = "172.18.0.3"
	firstRunDone(t, a)
	must(t, a, `UPDATE installations SET base_domain = 'svnmns.com' WHERE id = 1`)
	h := a.Handler()

	tb := &browser{t: t, h: h, addr: "172.18.0.3", host: "admin.svnmns.com", tunnel: true}
	if sw := tb.signIn("one@example.com", password); sw.Code != http.StatusFound {
		t.Fatalf("tunnel sign-in = %d", sw.Code)
	}

	cases := []struct {
		name   string
		host   string
		peer   string
		jar    []*http.Cookie
		header http.Header
	}{
		{
			name:   "direct with untrusted X-Forwarded-Proto",
			host:   "192.168.0.56:3000",
			peer:   "192.168.0.20",
			jar:    b.jar,
			header: http.Header{"Accept": {"text/html"}, "X-Forwarded-Proto": {"https"}},
		},
		{
			name: "trusted tunnel",
			host: "admin.svnmns.com",
			peer: "172.18.0.3",
			jar:  tb.jar,
			header: http.Header{
				"Accept":            {"text/html"},
				"Cf-Ray":            {"8f-MCI"},
				"Cf-Connecting-Ip":  {"203.0.113.1"},
				"X-Forwarded-Proto": {"https"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hdr := tc.header.Clone()
			for _, c := range tc.jar {
				hdr.Add("Cookie", c.Name+"="+c.Value)
			}
			w := request(h, "GET", tc.host, "/", tc.peer, hdr)
			if w.Code != http.StatusOK {
				t.Fatalf("GET / = %d", w.Code)
			}
			body := w.Body.String()
			contains(t, body, resourceStreamSource)
			for _, unwanted := range []string{`data-controller="resources"`, `data-resources-url-value`, `ws://`, `wss://`} {
				if strings.Contains(body, unwanted) {
					t.Errorf("unexpected %s in\n%s", unwanted, body)
				}
			}
		})
	}
}

func TestFlightBoardGantryWSAsset(t *testing.T) {
	a, b := signedIn(t)
	firstRunDone(t, a)
	must(t, a, `UPDATE installations SET base_domain = 'svnmns.com' WHERE id = 1`)
	b.h = a.Handler()

	page := b.do("GET", "/", nil).Body.String()
	match := regexp.MustCompile(`<script type="importmap">(.*?)</script>`).FindStringSubmatch(page)
	if match == nil {
		t.Fatalf("no importmap script on flight board:\n%s", page)
	}
	var parsed struct {
		Imports map[string]string `json:"imports"`
	}
	if err := json.Unmarshal([]byte(match[1]), &parsed); err != nil {
		t.Fatalf("parse importmap JSON: %v", err)
	}
	wsURL := parsed.Imports["@gantry/ws"]
	if !regexp.MustCompile(`^/assets/gantry/ws-[0-9a-f]+\.js$`).MatchString(wsURL) {
		t.Fatalf("importmap @gantry/ws = %q, want fingerprinted /assets/gantry/ws-<hex>.js", wsURL)
	}
	if _, ok := parsed.Imports["controllers/resources_controller"]; ok {
		t.Errorf("importmap still pins deleted controllers/resources_controller: %v", parsed.Imports)
	}
	contains(t, page, `<link rel="modulepreload" href="`+wsURL+`">`)

	req := httptest.NewRequest("GET", "http://mc.local"+wsURL, nil)
	rec := httptest.NewRecorder()
	b.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", wsURL, rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET %s Content-Type = %q, want javascript", wsURL, ct)
	}
	if !strings.Contains(rec.Body.String(), "gantry-turbo-stream-source") {
		t.Errorf("GET %s body does not register gantry-turbo-stream-source", wsURL)
	}
}

func TestFlightBoardRoutes(t *testing.T) {
	a, b := signedIn(t)
	must(t, a, `INSERT INTO installations (id, base_domain, cloudflare_connected_at, cloudflare_api_token) VALUES (1, 'svnmns.com', ?, ?)`, time.Now().Add(-time.Minute), crypt.Of("x"))
	firstRunDone(t, a)
	answer := a.Identity
	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer) }))
	defer ping.Close()
	a.SystemStatus.PingURL = func(string) string { return ping.URL }
	b.h = a.Handler()
	contains(t, b.do("GET", "/", nil).Body.String(), `Setup complete. Mission Control now lives at <span class="mono">admin.svnmns.com</span>`,
		`<li data-check="admin-route" data-state="go"><span class="mono state state--go">GO</span> <span><span>Route to admin.svnmns.com</span><small>Reaches this Mission Control through Cloudflare</small></span></li>`)
	b.host = "admin.svnmns.com"
	page := b.do("GET", "/", nil).Body.String()
	contains(t, page, `<small>You&#39;re using it now</small>`)
	if strings.Contains(page, "Setup complete.") {
		t.Error("the LAN notice on admin.")
	}
	b.host, answer = "", "someone else"
	a.SystemStatus = &systemstatus.Status{Identity: a.Identity, PingURL: func(string) string { return ping.URL }}
	b.h = a.Handler()
	contains(t, b.do("GET", "/", nil).Body.String(), `<div class="notice notice--hold" data-controller="refresh" data-refresh-every-value="10000">`)
}

func TestFlightBoardDomainSettings(t *testing.T) {
	a, b := signedIn(t)
	reachable(t, a)
	must(t, a, `INSERT INTO installations (id, base_domain, cloudflare_connected_at) VALUES (1, 'svnmns.com', CURRENT_TIMESTAMP)`)
	must(t, a, `INSERT INTO storage_locations (id, name, kind, is_default, acknowledged_at) VALUES (1, 'nas', 'nfs', TRUE, CURRENT_TIMESTAMP)`)
	must(t, a, `INSERT INTO projects (id, name, app_service, services, domains, default_subdomain, cloudflare_auto_config, domain_states, health, port) VALUES
		(1, 'custom', 'web', '["web"]', '["app.example.com"]', 0, 0, '{"app.example.com":{"state":"DNS OK"}}', '/', 80)`)
	page := b.do("GET", "/", nil).Body.String()
	contains(t, page,
		`class="flight__host host-chip--manual" href="https://app.example.com"`,
		`<small class="mono domain-state domain-state--manual" title="Cloudflare auto-config is off; manage DNS yourself">MANUAL</small>`)
	if strings.Contains(page, "custom.svnmns.com") {
		t.Errorf("disabled default subdomain shown on Flight Board:\n%s", page)
	}

	must(t, a, `INSERT INTO projects (id, name, app_service, services, domains, default_subdomain, cloudflare_auto_config, domain_states, health, port) VALUES
		(2, 'fallback', 'web', '["web"]', '[]', 1, 0, '{"fallback.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}', '/', 80)`)
	page = b.do("GET", "/", nil).Body.String()
	contains(t, page,
		`class="flight__host host-chip--not-live" href="https://fallback.svnmns.com"`,
		`<small class="mono domain-state domain-state--not-live" title="fallback after handover">NOT LIVE</small>`)
}
