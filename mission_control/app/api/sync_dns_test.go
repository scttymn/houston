package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/gantry/crypt"

	"github.com/scttymn/houston/mission_control/app"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare/cloudflaretest"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd/dockercmdtest"
	"github.com/scttymn/houston/mission_control/test/testapp"
)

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

func TestSyncDecoupledFromCloudflareAndComposeDomains(t *testing.T) {
	a, h, f := throughCloudflare(t)
	body := payload(map[string]any{"variables": []any{}})
	is(t, post(h, "POST", "/api/projects/sync", body, nil), 200, `{"project":"shop","host":"shop.svnmns.com","hosts":["shop.svnmns.com","shop.example.com"],"dns":"after_first_go",
		"domains":{"shop.example.com":{"state":"AFTER FIRST GO","reason":"pointed here once a deploy of shop is GO"}},"generation":1}`)
	if len(f.Calls()) != 0 {
		t.Errorf("initial sync called Cloudflare: %v", f.Calls())
	}

	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	exec(t, a, `UPDATE projects SET domain_states = '{"shop.example.com":{"state":"DNS OK","reason":null}}', maintenance_since = ? WHERE name = 'shop'`, time.Now())
	f.Record("zbase", cloudflare.Record{Type: "A", Name: "shop.svnmns.com", Content: "1.2.3.4"})
	f.Fail("Rate limited")

	changed := payload(map[string]any{"variables": []any{}, "domains": []string{"other.example.com"}})
	is(t, post(h, "POST", "/api/projects/sync", changed, nil), 200, `{"project":"shop","host":"shop.svnmns.com","hosts":["shop.svnmns.com","shop.example.com"],"dns":"per_host",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1,
		"warnings":["x-houston.domains and x-houston.default_subdomain in compose.yml are ignored after initial setup; manage domains in Mission Control or with houston domains"]}`)
	if len(f.Calls()) != 0 || f.Tunnel("acct", "tun") != "" {
		t.Errorf("sync touched Cloudflare or tunnel: calls=%v tunnel=%q", f.Calls(), f.Tunnel("acct", "tun"))
	}
	var savedDomains string
	a.DB.Read.QueryRow(`SELECT domains FROM projects WHERE name = 'shop'`).Scan(&savedDomains)
	if savedDomains != `["shop.example.com"]` {
		t.Errorf("sync overwrote domains: %s", savedDomains)
	}

	exec(t, a, `UPDATE projects SET default_subdomain = 0, cloudflare_auto_config = 0 WHERE name = 'shop'`)
	clean := payload(map[string]any{"variables": []any{}, "domains": []string{}})
	is(t, post(h, "POST", "/api/projects/sync", clean, nil), 200, `{"project":"shop","host":"shop.example.com","hosts":["shop.example.com"],"dns":"manual",
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"generation":1}`)
}

func TestSyncRefusesSeedDomainConflicts(t *testing.T) {
	_, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}}), nil)

	for _, body := range []string{
		payload(map[string]any{"name": "blog", "services": []string{"web"}, "variables": []any{}, "domains": []string{"blog.svnmns.com"}, "default_subdomain": false}),
		payload(map[string]any{"name": "blog", "services": []string{"web"}, "variables": []any{}, "domains": []string{"admin.svnmns.com"}}),
		payload(map[string]any{"name": "blog", "services": []string{"web"}, "variables": []any{}, "domains": []string{"shop.example.com"}}),
		payload(map[string]any{"name": "blog", "services": []string{"web"}, "variables": []any{}, "domains": []string{"shop.svnmns.com"}}),
	} {
		if w := post(h, "POST", "/api/projects/sync", body, nil); w.Code != 422 {
			t.Errorf("%s: got %d %s, want 422", body, w.Code, w.Body.String())
		}
	}
	if w := post(h, "POST", "/api/projects/sync", payload(map[string]any{"name": "legacy", "services": []string{"web"}, "variables": []any{}, "domains": []string{"legacy.svnmns.com"}}), nil); w.Code != 200 {
		t.Errorf("legacy own default host with default_subdomain omitted: got %d %s, want 200", w.Code, w.Body.String())
	}
	if len(f.Calls()) != 0 {
		t.Errorf("refused seed called Cloudflare: %v", f.Calls())
	}
}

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

func TestSyncRestoreCheckNeverTouchesDomainsOrCloudflare(t *testing.T) {
	a, h, f := throughCloudflare(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "domains": []string{"shop.example.com"}}), nil)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	switched := deploy(t, a, "shop", 2, "restore", "no_go", 2, sha1, "", time.Hour)
	exec(t, a, `UPDATE deploys SET sync_payload = ? WHERE id = ?`, payload(map[string]any{"variables": []any{}, "domains": []string{"new.example.com"}}), switched)
	checking := deploy(t, a, "shop", 3, "restore", "in_flight", 3, sha1, "restore-token", 0)

	check := payload(map[string]any{"variables": []any{}, "restore_deploy": checking, "serving_generation": 2, "serving_sha": sha1})
	w := post(h, "POST", "/api/projects/sync", check, http.Header{"X-Houston-Deploy-Token": {"restore-token"}})
	if w.Code != 200 {
		t.Fatalf("= %d %s", w.Code, w.Body.String())
	}
	if len(f.Calls()) != 0 {
		t.Errorf("restore check called Cloudflare: %v", f.Calls())
	}
	var savedDomains string
	a.DB.Read.QueryRow(`SELECT domains FROM projects WHERE name = 'shop'`).Scan(&savedDomains)
	if savedDomains != `["shop.example.com"]` {
		t.Errorf("restore check mutated domains: %s", savedDomains)
	}
}
