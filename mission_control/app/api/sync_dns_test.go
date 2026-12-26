package api_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/gantry/crypt"

	"github.com/scttymn/houston/mission_control/app"
	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare/cloudflaretest"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd/dockercmdtest"
	"github.com/scttymn/houston/mission_control/app/services/linking"
	"github.com/scttymn/houston/mission_control/test/testapp"
)

// throughCloudflare is the app with setup finished, DNS host by host
// through a fake Cloudflare (zones svnmns.com and example.com).
func throughCloudflare(t *testing.T) (*app.App, http.Handler, *cloudflaretest.Fake) {
	t.Helper()
	f := cloudflaretest.New(t)
	f.Zone("zbase", "svnmns.com", "active")
	f.Zone("zcom", "example.com", "active")
	a := testapp.New(t)
	a.Cloudflare = f.URL
	exec(t, a, `INSERT INTO installations (id, base_domain, dns_mode, cloudflare_zone_id, cloudflare_account_id, tunnel_id, cloudflare_api_token, cloudflare_connected_at)
		VALUES (1, 'svnmns.com', 'per_host', 'zbase', 'acct', 'tun', ?, ?)`, crypt.Of("cf-token"), time.Now())
	return a, a.Handler(), f
}

func names(records []cloudflare.Record) string {
	var out []string
	for _, r := range records {
		out = append(out, r.Name)
	}
	return strings.Join(out, " ")
}

// Before its first GO a project's names stay where they are; after it,
// every sync points them, and a dropped domain's record goes at switch/GO.
func TestSyncPointsDNS(t *testing.T) {
	a, h, f := throughCloudflare(t)
	body := payload(map[string]any{"variables": []any{}})
	is(t, post(h, "POST", "/api/projects/sync", body, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"after_first_go",
		"domains":{"shop.example.com":{"state":"AFTER FIRST GO","reason":"pointed here once a deploy of shop is GO"}},"generation":1}`)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "domains": []string{"shop.svnmns.com"}}), nil)
	post(h, "POST", "/api/projects/sync", body, nil)
	if len(f.Calls()) != 0 {
		t.Errorf("Cloudflare asked before the first GO (a domain dropped and back): %v", f.Calls())
	}

	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	is(t, post(h, "POST", "/api/projects/sync", body, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"per_host",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != "shop.svnmns.com | shop.example.com" {
		t.Errorf("records %s", got)
	}

	is(t, post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "domains": []string{"shop.svnmns.com"}}), nil), 200,
		`{"project":"shop","host":"shop.svnmns.com","dns":"per_host","domains":{},"generation":1}`)
	if got := names(f.Records("zcom")); got != "shop.example.com" {
		t.Errorf("dropped domain removed before switch: %q", got)
	}
	dropDeploy := startWithHosts(t, h, "shop", true, []string{"shop.svnmns.com"})
	is(t, report(h, dropDeploy.ID, dropDeploy.Token, `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)
	if got := names(f.Records("zcom")); got != "" {
		t.Errorf("the dropped domain's record is left after GO: %s", got)
	}

	f.Fail("Rate limited")
	is(t, post(h, "POST", "/api/projects/sync", body, nil), 502, `{"error":"Cloudflare said no while pointing shop.svnmns.com at the tunnel: Rate limited"}`)
}

// A host record Houston didn't make is someone else's: the sync is NO-GO.
func TestSyncRefusesAnotherRecord(t *testing.T) {
	a, h, f := throughCloudflare(t)
	body := payload(map[string]any{"variables": []any{}})
	post(h, "POST", "/api/projects/sync", body, nil)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	f.Record("zbase", cloudflare.Record{Type: "A", Name: "shop.svnmns.com", Content: "1.2.3.4"})
	is(t, post(h, "POST", "/api/projects/sync", body, nil), 422,
		`{"error":"NO-GO: shop.svnmns.com already exists and Houston didn't create it (no managed-by:houston comment). Remove it in Cloudflare, then deploy again."}`)
}

// A project in maintenance keeps every hostname on the page, custom domains
// a sync added included.
func TestSyncPushesMaintenanceRoutes(t *testing.T) {
	a, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}}), nil)
	if f.Tunnel("acct", "tun") != "" {
		t.Error("routes pushed for a project not in maintenance")
	}
	exec(t, a, `UPDATE projects SET maintenance_since = ?`, time.Now())
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "domains": []string{"shop.example.com", "www.example.com"}}), nil)
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"www.example.com","service":"http://mission-control:8080"}`) ||
		!strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
		t.Errorf("pushed %s", got)
	}
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.example.com"}}), nil)
	if got := f.Tunnel("acct", "tun"); strings.Contains(got, "shop.svnmns.com") || !strings.Contains(got, `{"hostname":"shop.example.com","service":"http://mission-control:8080"}`) {
		t.Errorf("pushed with default_subdomain off: %s", got)
	}
}

// A sync that goes on makes the project's volumes; one that holds doesn't
// (where they live can still be chosen), and Docker's no is the sync's.
func TestSyncPlacesVolumes(t *testing.T) {
	a := testapp.New(t)
	docker := &dockercmdtest.Fake{}
	docker.On(dockercmdtest.Fail(1, "no such volume"), "volume", "inspect")
	a.DockerCLI = docker
	exec(t, a, `INSERT INTO installations (id, base_domain, cloudflare_connected_at) VALUES (1, 'svnmns.com', ?)`, time.Now())
	h := a.Handler()
	volumes := []map[string]string{{"name": "data", "path": "/rails/storage"}}
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"volumes": volumes}), nil)
	if len(docker.Ran()) != 0 {
		t.Errorf("a HOLD made volumes: %v", docker.Ran())
	}
	secret(t, a, "shop", "SECRET_KEY_BASE", "s3cret")
	if w := post(h, "POST", "/api/projects/sync", payload(map[string]any{"volumes": volumes}), nil); w.Code != 200 ||
		strings.Join(docker.Ran(), "\n") != "volume inspect --format {{json .Options}} shop_data\nvolume create shop_data" {
		t.Errorf("= %d %s, ran %v", w.Code, w.Body.String(), docker.Ran())
	}

	docker.On(dockercmdtest.Fail(1, "disk full"), "volume", "create")
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"volumes": []map[string]string{{"name": "logs", "path": "/logs"}}}), nil)
	is(t, post(h, "POST", "/api/projects/sync", payload(map[string]any{"volumes": []map[string]string{{"name": "logs", "path": "/logs"}}}), nil), 422,
		`{"error":"couldn't create shop_logs: disk full"}`)
}

// A restore's check that catches its project up to a restore that switched
// silently points what that restore's kept compose.yml names.
func TestSyncRestoreCheckPointsAdopted(t *testing.T) {
	a, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "domains": []string{"shop.svnmns.com"}}), nil)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	switched := deploy(t, a, "shop", 2, "restore", "no_go", 2, sha1, "", time.Hour)
	exec(t, a, `UPDATE deploys SET sync_payload = ? WHERE id = ?`, payload(map[string]any{"variables": []any{}, "domains": []string{"shop.svnmns.com", "new.example.com"}}), switched)
	checking := deploy(t, a, "shop", 3, "restore", "in_flight", 3, sha1, "restore-token", 0)

	check := payload(map[string]any{"variables": []any{}, "restore_deploy": checking, "serving_generation": 2, "serving_sha": sha1})
	if w := post(h, "POST", "/api/projects/sync", check, http.Header{"X-Houston-Deploy-Token": {"restore-token"}}); w.Code != 200 {
		t.Fatalf("= %d %s", w.Code, w.Body.String())
	}
	if got := names(f.Records("zcom")); got != "new.example.com" {
		t.Errorf("the adopted domain's record: %q", got)
	}
}

func TestSyncRemovingDefaultHostFromDomainsKeepsRecord(t *testing.T) {
	a, h, f := throughCloudflare(t)
	withBoth := payload(map[string]any{"variables": []any{}, "domains": []string{"shop.svnmns.com", "shop.example.com"}})
	post(h, "POST", "/api/projects/sync", withBoth, nil)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	is(t, post(h, "POST", "/api/projects/sync", withBoth, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"per_host",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != "shop.svnmns.com | shop.example.com" {
		t.Fatalf("initial records = %q", got)
	}

	onlyCustom := payload(map[string]any{"variables": []any{}, "domains": []string{"shop.example.com"}})
	is(t, post(h, "POST", "/api/projects/sync", onlyCustom, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"per_host",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Errorf("default subdomain record in zbase = %q, want shop.svnmns.com", got)
	}
	if got := names(f.Records("zcom")); got != "shop.example.com" {
		t.Errorf("custom domain record in zcom = %q, want shop.example.com", got)
	}
}

func TestSyncDefaultSubdomainOptOut(t *testing.T) {
	a, h, f := throughCloudflare(t)

	is(t, post(h, "POST", "/api/projects/sync", payload(map[string]any{
		"variables": []any{}, "default_subdomain": false, "domains": []string{},
	}), nil), 422, `{"error":"compose.yml doesn't match what Houston expects","errors":{"default_subdomain":["can't be false without at least one domain in domains"]}}`)

	is(t, post(h, "POST", "/api/projects/sync", payload(map[string]any{
		"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.svnmns.com", "shop.example.com"},
	}), nil), 422, `{"error":"compose.yml doesn't match what Houston expects","errors":{"default_subdomain":["can't be false while domains lists shop.svnmns.com"]}}`)

	off := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.example.com"}})
	on := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{"shop.example.com"}})

	is(t, post(h, "POST", "/api/projects/sync", off, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"disabled",
		"domains":{"shop.example.com":{"state":"AFTER FIRST GO","reason":"pointed here once a deploy of shop is GO"}},"generation":1}`)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)

	is(t, post(h, "POST", "/api/projects/sync", off, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"disabled",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != " | shop.example.com" {
		t.Errorf("off records = %q, want \" | shop.example.com\"", got)
	}

	is(t, post(h, "POST", "/api/projects/sync", on, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"per_host",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != "shop.svnmns.com | shop.example.com" {
		t.Errorf("on records = %q, want \"shop.svnmns.com | shop.example.com\"", got)
	}

	offHeld := payload(map[string]any{"default_subdomain": false, "domains": []string{"shop.example.com"}})
	if w := post(h, "POST", "/api/projects/sync", offHeld, nil); w.Code != 422 {
		t.Fatalf("held sync = %d %s, want 422", w.Code, w.Body.String())
	}
	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Errorf("HOLD deleted default record in zbase: %q", got)
	}

	is(t, post(h, "POST", "/api/projects/sync", off, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"disabled",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != "shop.svnmns.com | shop.example.com" {
		t.Errorf("pre-GO off records = %q, want \"shop.svnmns.com | shop.example.com\"", got)
	}
	failed := startWithDefault(t, h, "shop", false)
	is(t, report(h, failed.ID, failed.Token, `{"status":"no_go","error":"build failed"}`), 200, `{"number":2,"status":"no_go"}`)
	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Errorf("NO-GO deleted default record in zbase: %q", got)
	}

	goDeploy := startWithDefault(t, h, "shop", false)
	is(t, report(h, goDeploy.ID, goDeploy.Token, `{"status":"go"}`), 200, `{"number":3,"status":"go"}`)
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != " | shop.example.com" {
		t.Errorf("post-GO off records = %q, want \" | shop.example.com\"", got)
	}

	is(t, post(h, "POST", "/api/projects/sync", on, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"per_host",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
	if got := names(f.Records("zbase")) + " | " + names(f.Records("zcom")); got != "shop.svnmns.com | shop.example.com" {
		t.Errorf("re-enabled records = %q, want \"shop.svnmns.com | shop.example.com\"", got)
	}

	is(t, post(h, "POST", "/api/projects/sync", off, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"disabled",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
	f.Fail("Rate limited")
	retryOne := startWithDefault(t, h, "shop", false)
	is(t, report(h, retryOne.ID, retryOne.Token, `{"status":"go"}`), 200, `{"number":4,"status":"go"}`)
	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Errorf("failed RemoveDomain still removed record: %q", got)
	}
	f.Fail("")
	retryTwo := startWithDefault(t, h, "shop", false)
	is(t, report(h, retryTwo.ID, retryTwo.Token, `{"status":"go"}`), 200, `{"number":5,"status":"go"}`)
	if got := names(f.Records("zbase")); got != "" {
		t.Errorf("subsequent GO did not retry removing default record: %q", got)
	}

	is(t, post(h, "POST", "/api/projects/sync", on, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"per_host",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
	switched := deploy(t, a, "shop", 6, "restore", "no_go", 2, sha1, "", time.Hour)
	exec(t, a, `UPDATE deploys SET sync_payload = ? WHERE id = ?`, off, switched)
	checking := deploy(t, a, "shop", 7, "restore", "in_flight", 3, sha1, "restore-token", 0)
	check := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.example.com"},
		"restore_deploy": checking, "serving_generation": 2, "serving_sha": sha1})
	is(t, post(h, "POST", "/api/projects/sync", check, http.Header{"X-Houston-Deploy-Token": {"restore-token"}}), 200,
		`{"project":"shop","host":"shop.svnmns.com","dns":"disabled","domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":2}`)
	if got := names(f.Records("zbase")); got != "" {
		t.Errorf("restore adopt off left default record in zbase: %q", got)
	}

	t.Run("foreign record preserved", func(t *testing.T) {
		a2, h2, f2 := throughCloudflare(t)
		post(h2, "POST", "/api/projects/sync", on, nil)
		deploy(t, a2, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		f2.Record("zbase", cloudflare.Record{Type: "A", Name: "shop.svnmns.com", Content: "1.2.3.4", Comment: "someone-else"})
		is(t, post(h2, "POST", "/api/projects/sync", off, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"disabled",
			"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
		d2 := startWithDefault(t, h2, "shop", false)
		is(t, report(h2, d2.ID, d2.Token, `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)
		recs := f2.Records("zbase")
		if len(recs) != 1 || recs[0].Name != "shop.svnmns.com" || recs[0].Content != "1.2.3.4" || recs[0].Comment != "someone-else" {
			t.Errorf("foreign record touched: %+v", recs)
		}
	})

	t.Run("wildcard mode skips default host delete", func(t *testing.T) {
		a3, h3, f3 := throughCloudflare(t)
		exec(t, a3, `UPDATE installations SET dns_mode = 'wildcard'`)
		post(h3, "POST", "/api/projects/sync", on, nil)
		deploy(t, a3, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		is(t, post(h3, "POST", "/api/projects/sync", off, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"disabled",
			"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
		d3 := startWithDefault(t, h3, "shop", false)
		is(t, report(h3, d3.ID, d3.Token, `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)
		for _, call := range f3.Calls() {
			if strings.Contains(call, "/zones/zbase/") {
				t.Errorf("wildcard mode asked Cloudflare about zbase: %s", call)
			}
		}
	})

	t.Run("warns on GO when no custom domain is pointed", func(t *testing.T) {
		a4, _, f4 := throughCloudflare(t)
		var logs bytes.Buffer
		a4.Log = slog.New(slog.NewTextHandler(&logs, nil))
		h4 := a4.Handler()

		post(h4, "POST", "/api/projects/sync", on, nil)
		deploy(t, a4, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		f4.Record("zcom", cloudflare.Record{Type: "A", Name: "shop.example.com", Content: "1.2.3.4", Comment: "old-host"})
		is(t, post(h4, "POST", "/api/projects/sync", on, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"per_host",
			"domains":{"shop.example.com":{"state":"NO-GO","reason":"shop.example.com has a record Houston didn't create for shop; remove it in Cloudflare to move the domain here"}},"generation":1}`)

		is(t, post(h4, "POST", "/api/projects/sync", off, nil), 200, `{"project":"shop","host":"shop.svnmns.com","dns":"disabled",
			"domains":{"shop.example.com":{"state":"NO-GO","reason":"shop.example.com has a record Houston didn't create for shop; remove it in Cloudflare to move the domain here"}},"generation":1}`)
		d4 := startWithDefault(t, h4, "shop", false)
		is(t, report(h4, d4.ID, d4.Token, `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)
		if got := names(f4.Records("zbase")); got != "" {
			t.Errorf("default record left in zbase: %q", got)
		}
		if !strings.Contains(logs.String(), "no custom domain is pointed") {
			t.Errorf("expected warning when no custom domain is pointed, got logs:\n%s", logs.String())
		}

		logs.Reset()
		f5 := cloudflaretest.New(t)
		f5.Zone("zbase", "svnmns.com", "active")
		f5.Zone("zcom", "example.com", "active")
		a4.Cloudflare = f5.URL
		h4 = a4.Handler()
		post(h4, "POST", "/api/projects/sync", on, nil)
		post(h4, "POST", "/api/projects/sync", off, nil)
		d5 := startWithDefault(t, h4, "shop", false)
		is(t, report(h4, d5.ID, d5.Token, `{"status":"go"}`), 200, `{"number":3,"status":"go"}`)
		if strings.Contains(logs.String(), "no custom domain is pointed") {
			t.Errorf("unexpected warning when custom domain is DNS OK, got logs:\n%s", logs.String())
		}
	})
}

func TestSyncCatchUpReconcilesDroppedCustomDomains(t *testing.T) {
	a, h, f := throughCloudflare(t)
	initial := payload(map[string]any{"variables": []any{}, "domains": []string{"old.example.com", "shop.example.com"}})
	post(h, "POST", "/api/projects/sync", initial, nil)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	post(h, "POST", "/api/projects/sync", initial, nil)
	if got := sortedNames(f.Records("zcom")); got != "old.example.com shop.example.com" {
		t.Fatalf("initial zcom = %q", got)
	}

	switched := deploy(t, a, "shop", 2, "restore", "no_go", 2, sha1, "", time.Hour)
	kept := payload(map[string]any{"variables": []any{}, "domains": []string{"mid.example.com", "shop.example.com"}})
	exec(t, a, `UPDATE deploys SET sync_payload = ? WHERE id = ?`, kept, switched)

	next := payload(map[string]any{"variables": []any{}, "domains": []string{"new.example.com", "shop.example.com"},
		"serving_generation": 2, "serving_sha": sha1})
	if w := post(h, "POST", "/api/projects/sync", next, nil); w.Code != 200 {
		t.Fatalf("sync = %d %s", w.Code, w.Body.String())
	}
	if got := sortedNames(f.Records("zcom")); got != "new.example.com shop.example.com" {
		t.Errorf("zcom after CatchUp + Sync = %q, want \"new.example.com shop.example.com\"", got)
	}

	switched2 := deploy(t, a, "shop", 3, "restore", "no_go", 3, sha1, "", time.Hour)
	kept2 := payload(map[string]any{"variables": []any{}, "domains": []string{"mid2.example.com"}})
	exec(t, a, `UPDATE deploys SET sync_payload = ? WHERE id = ?`, kept2, switched2)

	readded := payload(map[string]any{"variables": []any{}, "domains": []string{"shop.example.com"},
		"serving_generation": 3, "serving_sha": sha1})
	if w := post(h, "POST", "/api/projects/sync", readded, nil); w.Code != 200 {
		t.Fatalf("readded sync = %d %s", w.Code, w.Body.String())
	}
	if got := sortedNames(f.Records("zcom")); got != "shop.example.com" {
		t.Errorf("zcom after re-adding domain dropped by CatchUp = %q, want \"shop.example.com\"", got)
	}
}

func TestSyncMaintenanceDefaultSubdomainOffWaitsForGo(t *testing.T) {
	a, h, f := throughCloudflare(t)
	exec(t, a, `UPDATE installations SET dns_mode = ''`)

	on := payload(map[string]any{"variables": []any{}, "domains": []string{"shop.example.com"}})
	post(h, "POST", "/api/projects/sync", on, nil)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	exec(t, a, `UPDATE projects SET maintenance_since = ?`, time.Now())
	post(h, "POST", "/api/projects/sync", on, nil)
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
		t.Fatalf("initial tunnel routes missing shop.svnmns.com: %s", got)
	}

	offHeld := payload(map[string]any{"default_subdomain": false, "domains": []string{"shop.example.com", "www.example.com"}})
	if w := post(h, "POST", "/api/projects/sync", offHeld, nil); w.Code != 422 {
		t.Fatalf("held sync = %d %s, want 422", w.Code, w.Body.String())
	}
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) ||
		!strings.Contains(got, `{"hostname":"www.example.com","service":"http://mission-control:8080"}`) {
		t.Errorf("HOLD dropped default host or missed new custom domain in maintenance routes: %s", got)
	}

	rules, err := dns.Rules(t.Context(), models.New(a.DB.Read), "svnmns.com", a.Services)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(rules, func(r dns.Rule) bool { return r.Hostname == "shop.svnmns.com" }) {
		t.Errorf("dns.Rules omitted retiring default host before GO: %+v", rules)
	}

	blog := payload(map[string]any{"name": "blog", "services": []string{"web"}, "domains": []string{}, "variables": []any{}})
	post(h, "POST", "/api/projects/sync", blog, nil)
	exec(t, a, `UPDATE projects SET maintenance_since = ? WHERE name = 'blog'`, time.Now())
	post(h, "POST", "/api/projects/sync", blog, nil)
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
		t.Errorf("another project's maintenance sync wiped shop's retiring default host: %s", got)
	}

	off := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.example.com", "www.example.com"}})
	if w := post(h, "POST", "/api/projects/sync", off, nil); w.Code != 200 {
		t.Fatalf("retry sync = %d %s, want 200", w.Code, w.Body.String())
	}
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
		t.Errorf("retry sync before GO dropped shop.svnmns.com from maintenance routes: %s", got)
	}

	failed := startWithDefault(t, h, "shop", false)
	is(t, report(h, failed.ID, failed.Token, `{"status":"no_go","error":"build failed"}`), 200, `{"number":2,"status":"no_go"}`)
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
		t.Errorf("NO-GO dropped shop.svnmns.com from maintenance routes: %s", got)
	}

	goDeploy := startWithDefault(t, h, "shop", false)
	is(t, report(h, goDeploy.ID, goDeploy.Token, `{"status":"go"}`), 200, `{"number":3,"status":"go"}`)
	if got := f.Tunnel("acct", "tun"); strings.Contains(got, "shop.svnmns.com") ||
		!strings.Contains(got, `{"hostname":"shop.example.com","service":"http://mission-control:8080"}`) ||
		!strings.Contains(got, `{"hostname":"www.example.com","service":"http://mission-control:8080"}`) {
		t.Errorf("GO did not reconcile maintenance routes: %s", got)
	}

	if w := post(h, "POST", "/api/projects/sync", off, nil); w.Code != 200 {
		t.Fatalf("post-GO sync = %d %s, want 200", w.Code, w.Body.String())
	}
	if got := f.Tunnel("acct", "tun"); strings.Contains(got, "shop.svnmns.com") {
		t.Errorf("sync after GO re-injected disabled default host into maintenance routes: %s", got)
	}
}

func TestClaimedDeployDefaultOnSurvivesInterleavedOptOutSync(t *testing.T) {
	a, h, f := throughCloudflare(t)
	on := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{"shop.example.com"}})
	off := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.example.com"}})

	post(h, "POST", "/api/projects/sync", on, nil)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	exec(t, a, `UPDATE projects SET maintenance_since = ?`, time.Now())
	if w := post(h, "POST", "/api/projects/sync", on, nil); w.Code != 200 {
		t.Fatalf("initial sync = %d %s", w.Code, w.Body.String())
	}
	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Fatalf("initial zbase = %q", got)
	}
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
		t.Fatalf("initial tunnel routes missing shop.svnmns.com: %s", got)
	}

	bID := deploy(t, a, "shop", 2, "deploy", "in_flight", 1, sha1, "token-b", 0)
	claimedOn := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{"shop.example.com"}, "claimed_deploy": bID})
	if w := post(h, "POST", "/api/projects/sync", claimedOn, http.Header{"X-Houston-Deploy-Token": {"token-b"}}); w.Code != 200 {
		t.Fatalf("claimed sync B = %d %s", w.Code, w.Body.String())
	}

	if w := post(h, "POST", "/api/projects/sync", off, nil); w.Code != 200 {
		t.Fatalf("unclaimed opt-out sync = %d %s", w.Code, w.Body.String())
	}
	if w := post(h, "POST", "/api/projects/shop/deploys", `{"sha":"`+sha1+`","ref":"refs/heads/main","default_subdomain":false}`, nil); w.Code != 409 {
		t.Fatalf("manual StartDeploy while B in flight = %d %s, want 409", w.Code, w.Body.String())
	}

	is(t, report(h, bID, "token-b", `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
	is(t, report(h, bID, "token-b", `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)

	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Errorf("B's GO deleted live default host in zbase: %q, want shop.svnmns.com", got)
	}
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
		t.Errorf("B's GO dropped live default host from maintenance routes: %s", got)
	}
	var ds int64
	a.DB.Read.QueryRow(`SELECT default_subdomain FROM projects WHERE name = 'shop'`).Scan(&ds)
	if ds == 0 {
		t.Errorf("projects.default_subdomain = %d after B (default on) switched; must not retire to 0", ds)
	}

	cID := deploy(t, a, "shop", 3, "deploy", "in_flight", 1, sha1, "token-c", 0)
	claimedOff := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.example.com"}, "claimed_deploy": cID})
	if w := post(h, "POST", "/api/projects/sync", claimedOff, http.Header{"X-Houston-Deploy-Token": {"token-c"}}); w.Code != 200 {
		t.Fatalf("claimed sync C = %d %s", w.Code, w.Body.String())
	}
	is(t, report(h, cID, "token-c", `{"step":"Clean up"}`), 200, `{"number":3,"status":"in_flight"}`)
	if got := names(f.Records("zbase")); got != "" {
		t.Errorf("C's switch left default host in zbase: %q", got)
	}
	if got := f.Tunnel("acct", "tun"); strings.Contains(got, "shop.svnmns.com") ||
		!strings.Contains(got, `{"hostname":"shop.example.com","service":"http://mission-control:8080"}`) {
		t.Errorf("C's switch did not drop default host from maintenance routes: %s", got)
	}
	is(t, report(h, cID, "token-c", `{"status":"go"}`), 200, `{"number":3,"status":"go"}`)
	a.DB.Read.QueryRow(`SELECT default_subdomain FROM projects WHERE name = 'shop'`).Scan(&ds)
	if ds != 0 {
		t.Errorf("projects.default_subdomain = %d after C switched, want 0", ds)
	}
}

func TestClaimedDeployDefaultOnSurvivesLinkingSaveOptOut(t *testing.T) {
	a, h, f := throughCloudflare(t)
	on := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{"shop.example.com"}})

	post(h, "POST", "/api/projects/sync", on, nil)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	exec(t, a, `UPDATE projects SET maintenance_since = ?`, time.Now())
	if w := post(h, "POST", "/api/projects/sync", on, nil); w.Code != 200 {
		t.Fatalf("initial sync = %d %s", w.Code, w.Body.String())
	}

	bID := deploy(t, a, "shop", 2, "deploy", "in_flight", 1, sha1, "token-b", 0)
	claimedOn := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{"shop.example.com"}, "claimed_deploy": bID})
	if w := post(h, "POST", "/api/projects/sync", claimedOn, http.Header{"X-Houston-Deploy-Token": {"token-b"}}); w.Code != 200 {
		t.Fatalf("claimed sync B = %d %s", w.Code, w.Body.String())
	}

	optOutCompose := strings.Replace(shopCompose, "domains: [shop.example.com]", "default_subdomain: false\n  domains: [shop.example.com]", 1)
	repo(t, a, optOutCompose, true)
	now := time.Now()
	link, err := linking.Start(t.Context(), a.DB, "svnmns.com", "git@github.com:scttymn/shop.git", now)
	if err != nil {
		t.Fatal(err)
	}
	found, problems, err := linking.Read(t.Context(), a.DB, a.Git, link, "", "", now)
	if err != nil || found == nil || problems != "" {
		t.Fatalf("linking.Read = %+v, %q, %v", found, problems, err)
	}
	link, err = models.New(a.DB.Read).LinkByID(t.Context(), link.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := linking.Save(t.Context(), a.DB, link, nil, now); err != nil {
		t.Fatal(err)
	}

	is(t, report(h, bID, "token-b", `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
	is(t, report(h, bID, "token-b", `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)

	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Errorf("B's GO after linking.Save deleted live default host in zbase: %q", got)
	}
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
		t.Errorf("B's GO after linking.Save dropped live default host from maintenance routes: %s", got)
	}
}

func TestSwitchedStepRetiresAndReconcilesRetiringProject(t *testing.T) {
	a, h, f := throughCloudflare(t)
	on := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{"shop.example.com"}})

	post(h, "POST", "/api/projects/sync", on, nil)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	exec(t, a, `UPDATE projects SET maintenance_since = ?`, time.Now())
	if w := post(h, "POST", "/api/projects/sync", on, nil); w.Code != 200 {
		t.Fatalf("initial sync = %d %s", w.Code, w.Body.String())
	}

	dID := deploy(t, a, "shop", 2, "deploy", "in_flight", 1, sha1, "token-off", 0)
	claimedOff := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.example.com"}, "claimed_deploy": dID})
	if w := post(h, "POST", "/api/projects/sync", claimedOff, http.Header{"X-Houston-Deploy-Token": {"token-off"}}); w.Code != 200 {
		t.Fatalf("claimed sync off = %d %s", w.Code, w.Body.String())
	}
	if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
		t.Fatalf("before Clean up zbase = %q", got)
	}
	if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
		t.Fatalf("before Clean up tunnel missing shop.svnmns.com: %s", got)
	}

	is(t, report(h, dID, "token-off", `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
	var ds int64
	a.DB.Read.QueryRow(`SELECT default_subdomain FROM projects WHERE name = 'shop'`).Scan(&ds)
	if ds != 0 {
		t.Errorf("projects.default_subdomain after Clean up = %d, want 0", ds)
	}
	if got := f.Tunnel("acct", "tun"); strings.Contains(got, "shop.svnmns.com") ||
		!strings.Contains(got, `{"hostname":"shop.example.com","service":"http://mission-control:8080"}`) {
		t.Errorf("tunnel routes after Clean up still hold retired default host: %s", got)
	}
	if got := names(f.Records("zbase")); got != "" {
		t.Errorf("zbase after Clean up still holds retired default host: %q", got)
	}
}

func TestHandDeployInterleavingAndUnknownDefaultSubdomain(t *testing.T) {
	on := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{"shop.example.com"}})
	off := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.example.com"}})

	t.Run("hand deploy with default on survives opt-out sync between Sync and StartDeploy", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		post(h, "POST", "/api/projects/sync", on, nil)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		exec(t, a, `UPDATE projects SET maintenance_since = ?`, time.Now())
		if w := post(h, "POST", "/api/projects/sync", on, nil); w.Code != 200 {
			t.Fatalf("sync = %d %s", w.Code, w.Body.String())
		}

		if w := post(h, "POST", "/api/projects/sync", off, nil); w.Code != 200 {
			t.Fatalf("interleaved opt-out sync = %d %s", w.Code, w.Body.String())
		}

		d := startWithDefault(t, h, "shop", true)
		is(t, report(h, d.ID, d.Token, `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
		is(t, report(h, d.ID, d.Token, `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)

		if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
			t.Errorf("hand deploy (default on) deleted live default host: %q", got)
		}
		if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
			t.Errorf("hand deploy (default on) dropped maintenance route: %s", got)
		}
	})

	t.Run("deploy with unknown default_subdomain does not retire or delete live host", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		post(h, "POST", "/api/projects/sync", on, nil)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		exec(t, a, `UPDATE projects SET maintenance_since = ?`, time.Now())
		post(h, "POST", "/api/projects/sync", on, nil)
		post(h, "POST", "/api/projects/sync", off, nil)

		d := start(t, h, "shop")
		is(t, report(h, d.ID, d.Token, `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
		is(t, report(h, d.ID, d.Token, `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)

		if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
			t.Errorf("unknown default_subdomain deploy deleted default host: %q", got)
		}
		if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
			t.Errorf("unknown default_subdomain deploy dropped maintenance route: %s", got)
		}
		var ds int64
		a.DB.Read.QueryRow(`SELECT default_subdomain FROM projects WHERE name = 'shop'`).Scan(&ds)
		if ds != 2 {
			t.Errorf("projects.default_subdomain = %d, want 2 (retiring)", ds)
		}
	})

	t.Run("opt-out deploy does not delete default host if project was turned back on before GO", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		post(h, "POST", "/api/projects/sync", on, nil)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		exec(t, a, `UPDATE projects SET maintenance_since = ?`, time.Now())
		post(h, "POST", "/api/projects/sync", on, nil)

		dID := deploy(t, a, "shop", 2, "deploy", "in_flight", 1, sha1, "tok-off", 0)
		claimedOff := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"shop.example.com"}, "claimed_deploy": dID})
		if w := post(h, "POST", "/api/projects/sync", claimedOff, http.Header{"X-Houston-Deploy-Token": {"tok-off"}}); w.Code != 200 {
			t.Fatalf("claimed sync off = %d %s", w.Code, w.Body.String())
		}

		if w := post(h, "POST", "/api/projects/sync", on, nil); w.Code != 200 {
			t.Fatalf("re-enable sync = %d %s", w.Code, w.Body.String())
		}

		is(t, report(h, dID, "tok-off", `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
		is(t, report(h, dID, "tok-off", `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)

		if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
			t.Errorf("GO deleted re-enabled default host: %q", got)
		}
		if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"}`) {
			t.Errorf("GO dropped re-enabled default host from maintenance routes: %s", got)
		}
		var ds int64
		a.DB.Read.QueryRow(`SELECT default_subdomain FROM projects WHERE name = 'shop'`).Scan(&ds)
		if ds != 1 {
			t.Errorf("projects.default_subdomain = %d, want 1", ds)
		}
	})

	t.Run("first deploy with default on survives interleaved opt-out sync before first GO", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		post(h, "POST", "/api/projects/sync", on, nil)
		dID := deploy(t, a, "shop", 1, "deploy", "in_flight", 1, sha1, "tok-first", 0)
		claimedOn := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{"shop.example.com"}, "claimed_deploy": dID})
		if w := post(h, "POST", "/api/projects/sync", claimedOn, http.Header{"X-Houston-Deploy-Token": {"tok-first"}}); w.Code != 200 {
			t.Fatalf("claimed sync on = %d %s", w.Code, w.Body.String())
		}
		if w := post(h, "POST", "/api/projects/sync", off, nil); w.Code != 200 {
			t.Fatalf("interleaved opt-out sync = %d %s", w.Code, w.Body.String())
		}
		is(t, report(h, dID, "tok-first", `{"step":"Clean up"}`), 200, `{"number":1,"status":"in_flight"}`)
		is(t, report(h, dID, "tok-first", `{"status":"go"}`), 200, `{"number":1,"status":"go"}`)

		if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
			t.Errorf("first GO with default on missed pointing default host: %q", got)
		}
		var ds int64
		a.DB.Read.QueryRow(`SELECT default_subdomain FROM projects WHERE name = 'shop'`).Scan(&ds)
		if ds != 2 {
			t.Errorf("projects.default_subdomain = %d, want 2 (retiring)", ds)
		}
	})
}

func sortedNames(records []cloudflare.Record) string {
	var out []string
	for _, r := range records {
		out = append(out, r.Name)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func TestSyncDroppedCustomDomainsWaitForSwitch(t *testing.T) {
	t.Run("default off swapping custom domain keeps old record through HOLD and NO-GO until switch", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		domA := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"a.example.com"}})
		post(h, "POST", "/api/projects/sync", domA, nil)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		if w := post(h, "POST", "/api/projects/sync", domA, nil); w.Code != 200 {
			t.Fatalf("initial sync = %d %s", w.Code, w.Body.String())
		}
		if got := sortedNames(f.Records("zcom")); got != "a.example.com" {
			t.Fatalf("initial zcom = %q", got)
		}

		domBHeld := payload(map[string]any{"default_subdomain": false, "domains": []string{"b.example.com"}})
		if w := post(h, "POST", "/api/projects/sync", domBHeld, nil); w.Code != 422 {
			t.Fatalf("held sync = %d %s, want 422", w.Code, w.Body.String())
		}
		if got := sortedNames(f.Records("zcom")); got != "a.example.com b.example.com" {
			t.Errorf("zcom after HOLD = %q, want \"a.example.com b.example.com\"", got)
		}

		d2 := deploy(t, a, "shop", 2, "deploy", "in_flight", 1, sha1, "tok-2", 0)
		domB := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"b.example.com"}, "claimed_deploy": d2})
		if w := post(h, "POST", "/api/projects/sync", domB, http.Header{"X-Houston-Deploy-Token": {"tok-2"}}); w.Code != 200 {
			t.Fatalf("retry sync = %d %s", w.Code, w.Body.String())
		}
		is(t, report(h, d2, "tok-2", `{"status":"no_go","error":"build failed"}`), 200, `{"number":2,"status":"no_go"}`)
		if got := sortedNames(f.Records("zcom")); got != "a.example.com b.example.com" {
			t.Errorf("zcom after NO-GO = %q, want \"a.example.com b.example.com\"", got)
		}

		d3 := deploy(t, a, "shop", 3, "deploy", "in_flight", 1, sha1, "tok-3", 0)
		domB3 := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"b.example.com"}, "claimed_deploy": d3})
		if w := post(h, "POST", "/api/projects/sync", domB3, http.Header{"X-Houston-Deploy-Token": {"tok-3"}}); w.Code != 200 {
			t.Fatalf("sync #3 = %d %s", w.Code, w.Body.String())
		}
		is(t, report(h, d3, "tok-3", `{"step":"Clean up"}`), 200, `{"number":3,"status":"in_flight"}`)
		if got := sortedNames(f.Records("zcom")); got != "b.example.com" {
			t.Errorf("zcom after switch = %q, want \"b.example.com\"", got)
		}
		is(t, report(h, d3, "tok-3", `{"status":"go"}`), 200, `{"number":3,"status":"go"}`)
		if got := sortedNames(f.Records("zcom")); got != "b.example.com" {
			t.Errorf("zcom after GO = %q, want \"b.example.com\"", got)
		}
	})

	t.Run("default off turning default on and dropping custom domain keeps old record until switch", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		domA := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"a.example.com"}})
		post(h, "POST", "/api/projects/sync", domA, nil)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		if w := post(h, "POST", "/api/projects/sync", domA, nil); w.Code != 200 {
			t.Fatalf("initial sync = %d %s", w.Code, w.Body.String())
		}

		onEmptyHeld := payload(map[string]any{"default_subdomain": true, "domains": []string{}})
		if w := post(h, "POST", "/api/projects/sync", onEmptyHeld, nil); w.Code != 422 {
			t.Fatalf("held sync = %d %s, want 422", w.Code, w.Body.String())
		}
		if got := sortedNames(f.Records("zcom")); got != "a.example.com" {
			t.Errorf("zcom after HOLD = %q, want \"a.example.com\"", got)
		}

		d2 := deploy(t, a, "shop", 2, "deploy", "in_flight", 1, sha1, "tok-2", 0)
		onEmpty2 := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{}, "claimed_deploy": d2})
		if w := post(h, "POST", "/api/projects/sync", onEmpty2, http.Header{"X-Houston-Deploy-Token": {"tok-2"}}); w.Code != 200 {
			t.Fatalf("sync #2 = %d %s", w.Code, w.Body.String())
		}
		is(t, report(h, d2, "tok-2", `{"status":"no_go","error":"health check failed"}`), 200, `{"number":2,"status":"no_go"}`)
		if got := sortedNames(f.Records("zcom")); got != "a.example.com" {
			t.Errorf("zcom after NO-GO = %q, want \"a.example.com\"", got)
		}

		d3 := deploy(t, a, "shop", 3, "deploy", "in_flight", 1, sha1, "tok-3", 0)
		onEmpty3 := payload(map[string]any{"variables": []any{}, "default_subdomain": true, "domains": []string{}, "claimed_deploy": d3})
		if w := post(h, "POST", "/api/projects/sync", onEmpty3, http.Header{"X-Houston-Deploy-Token": {"tok-3"}}); w.Code != 200 {
			t.Fatalf("sync #3 = %d %s", w.Code, w.Body.String())
		}
		is(t, report(h, d3, "tok-3", `{"status":"go"}`), 200, `{"number":3,"status":"go"}`)
		if got := names(f.Records("zbase")) + " | " + sortedNames(f.Records("zcom")); got != "shop.svnmns.com | " {
			t.Errorf("records after GO = %q, want \"shop.svnmns.com | \"", got)
		}
	})

	t.Run("re-adding dropped domain before switch keeps its record", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		domA := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"a.example.com"}})
		post(h, "POST", "/api/projects/sync", domA, nil)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		post(h, "POST", "/api/projects/sync", domA, nil)

		d2 := deploy(t, a, "shop", 2, "deploy", "in_flight", 1, sha1, "tok-2", 0)
		domB := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"b.example.com"}, "claimed_deploy": d2})
		if w := post(h, "POST", "/api/projects/sync", domB, http.Header{"X-Houston-Deploy-Token": {"tok-2"}}); w.Code != 200 {
			t.Fatalf("sync B = %d %s", w.Code, w.Body.String())
		}
		if got := sortedNames(f.Records("zcom")); got != "a.example.com b.example.com" {
			t.Fatalf("zcom before re-add = %q, want \"a.example.com b.example.com\"", got)
		}

		domAB := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"a.example.com", "b.example.com"}})
		if w := post(h, "POST", "/api/projects/sync", domAB, nil); w.Code != 200 {
			t.Fatalf("re-add sync = %d %s", w.Code, w.Body.String())
		}
		is(t, report(h, d2, "tok-2", `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
		is(t, report(h, d2, "tok-2", `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)
		if got := sortedNames(f.Records("zcom")); got != "a.example.com b.example.com" {
			t.Errorf("zcom after switch with re-added domain = %q, want \"a.example.com b.example.com\"", got)
		}
	})

	t.Run("multiple syncs before switch and Cloudflare retry on later GO", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		domA := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"a.example.com"}})
		post(h, "POST", "/api/projects/sync", domA, nil)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		post(h, "POST", "/api/projects/sync", domA, nil)

		if w := post(h, "POST", "/api/projects/sync", payload(map[string]any{"default_subdomain": false, "domains": []string{"b.example.com"}}), nil); w.Code != 422 {
			t.Fatalf("sync 1 = %d %s", w.Code, w.Body.String())
		}
		if w := post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"c.example.com"}}), nil); w.Code != 200 {
			t.Fatalf("sync 2 = %d %s", w.Code, w.Body.String())
		}
		if got := sortedNames(f.Records("zcom")); got != "a.example.com b.example.com c.example.com" {
			t.Fatalf("zcom before switch = %q", got)
		}

		f.Fail("Rate limited")
		d2 := startWithHosts(t, h, "shop", false, []string{"c.example.com"})
		is(t, report(h, d2.ID, d2.Token, `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
		is(t, report(h, d2.ID, d2.Token, `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)
		if got := sortedNames(f.Records("zcom")); got != "a.example.com b.example.com c.example.com" {
			t.Errorf("zcom after failed RemoveDomain = %q", got)
		}

		f.Fail("")
		d3 := startWithHosts(t, h, "shop", false, []string{"c.example.com"})
		is(t, report(h, d3.ID, d3.Token, `{"status":"go"}`), 200, `{"number":3,"status":"go"}`)
		if got := sortedNames(f.Records("zcom")); got != "c.example.com" {
			t.Errorf("zcom after retry GO = %q, want \"c.example.com\"", got)
		}

		callsBefore := len(f.Calls())
		d4 := startWithHosts(t, h, "shop", false, []string{"c.example.com"})
		is(t, report(h, d4.ID, d4.Token, `{"status":"go"}`), 200, `{"number":4,"status":"go"}`)
		for _, call := range f.Calls()[callsBefore:] {
			if strings.Contains(call, "/zones/zcom/") {
				t.Errorf("subsequent GO asked Cloudflare about zcom after cleanup: %s", call)
			}
		}
	})

	t.Run("interleaving: in-flight deploy serving a.example.com survives unrelated drop sync", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		domA := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"a.example.com"}})
		domB := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"b.example.com"}})
		post(h, "POST", "/api/projects/sync", domA, nil)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		exec(t, a, `UPDATE projects SET maintenance_since = ?`, time.Now())
		post(h, "POST", "/api/projects/sync", domA, nil)

		bID := deploy(t, a, "shop", 2, "deploy", "in_flight", 1, sha1, "tok-b", 0)
		claimedA := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"a.example.com"}, "claimed_deploy": bID})
		if w := post(h, "POST", "/api/projects/sync", claimedA, http.Header{"X-Houston-Deploy-Token": {"tok-b"}}); w.Code != 200 {
			t.Fatalf("claimed sync B = %d %s", w.Code, w.Body.String())
		}

		if w := post(h, "POST", "/api/projects/sync", domB, nil); w.Code != 200 {
			t.Fatalf("interleaved sync = %d %s", w.Code, w.Body.String())
		}

		is(t, report(h, bID, "tok-b", `{"step":"Clean up"}`), 200, `{"number":2,"status":"in_flight"}`)
		is(t, report(h, bID, "tok-b", `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)
		if got := sortedNames(f.Records("zcom")); got != "a.example.com b.example.com" {
			t.Errorf("B's GO deleted live custom domain: %q", got)
		}
		if got := f.Tunnel("acct", "tun"); !strings.Contains(got, `{"hostname":"a.example.com","service":"http://mission-control:8080"}`) {
			t.Errorf("B's GO dropped live custom domain from maintenance routes: %s", got)
		}

		d3 := startWithHosts(t, h, "shop", false, []string{"a.example.com"})
		is(t, report(h, d3.ID, d3.Token, `{"status":"go"}`), 200, `{"number":3,"status":"go"}`)
		if got := sortedNames(f.Records("zcom")); got != "a.example.com b.example.com" {
			t.Errorf("hand deploy (with a.example.com) deleted live custom domain: %q", got)
		}

		d4 := start(t, h, "shop")
		is(t, report(h, d4.ID, d4.Token, `{"step":"Clean up"}`), 200, `{"number":4,"status":"in_flight"}`)
		is(t, report(h, d4.ID, d4.Token, `{"status":"go"}`), 200, `{"number":4,"status":"go"}`)
		if got := sortedNames(f.Records("zcom")); got != "a.example.com b.example.com" {
			t.Errorf("deploy with unknown domains deleted retiring custom domain: %q", got)
		}

		cID := deploy(t, a, "shop", 5, "deploy", "in_flight", 1, sha1, "tok-c", 0)
		claimedB := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"b.example.com"}, "claimed_deploy": cID})
		if w := post(h, "POST", "/api/projects/sync", claimedB, http.Header{"X-Houston-Deploy-Token": {"tok-c"}}); w.Code != 200 {
			t.Fatalf("claimed sync C = %d %s", w.Code, w.Body.String())
		}
		is(t, report(h, cID, "tok-c", `{"step":"Clean up"}`), 200, `{"number":5,"status":"in_flight"}`)
		if got := sortedNames(f.Records("zcom")); got != "b.example.com" {
			t.Errorf("C's switch left dropped custom domain: %q", got)
		}
		if got := f.Tunnel("acct", "tun"); strings.Contains(got, "a.example.com") ||
			!strings.Contains(got, `{"hostname":"b.example.com","service":"http://mission-control:8080"}`) {
			t.Errorf("C's switch did not drop retired custom domain from maintenance routes: %s", got)
		}
	})

	t.Run("foreign custom domain record preserved on switch", func(t *testing.T) {
		a, h, f := throughCloudflare(t)
		domA := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"a.example.com"}})
		post(h, "POST", "/api/projects/sync", domA, nil)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		f.Record("zcom", cloudflare.Record{Type: "A", Name: "a.example.com", Content: "1.2.3.4", Comment: "someone-else"})
		post(h, "POST", "/api/projects/sync", domA, nil)

		domB := payload(map[string]any{"variables": []any{}, "default_subdomain": false, "domains": []string{"b.example.com"}})
		post(h, "POST", "/api/projects/sync", domB, nil)
		d2 := startWithHosts(t, h, "shop", false, []string{"b.example.com"})
		is(t, report(h, d2.ID, d2.Token, `{"status":"go"}`), 200, `{"number":2,"status":"go"}`)

		var foundForeign bool
		for _, rec := range f.Records("zcom") {
			if rec.Name == "a.example.com" && rec.Content == "1.2.3.4" && rec.Comment == "someone-else" {
				foundForeign = true
			}
		}
		if !foundForeign {
			t.Errorf("foreign record touched: %+v", f.Records("zcom"))
		}
	})
}
