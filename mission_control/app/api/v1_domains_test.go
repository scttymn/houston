package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/scttymn/houston/mission_control/app"
	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare/cloudflaretest"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd/dockercmdtest"
)

func v1DomainsWorld(t *testing.T) (*app.App, http.Handler, *cloudflaretest.Fake, *dockercmdtest.Fake) {
	t.Helper()
	a, _, f := throughCloudflare(t)
	docker := &dockercmdtest.Fake{}
	a.DockerCLI = docker
	exec(t, a, `INSERT INTO api_tokens (name, token_digest) VALUES ('laptop', ?)`, models.Digest(personal))
	h := a.Handler()
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}, "domains": []string{}}), nil)
	return a, h, f, docker
}

func proxyJSON(entries map[string][]string) string {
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

func TestV1DomainsUnservedAndErrors(t *testing.T) {
	a, h, f, docker := v1DomainsWorld(t)

	is(t, v1(h, "GET", "/projects/shop/domains", personal, "", nil), 200, `{
		"default_subdomain":true,
		"default_host":"shop.svnmns.com",
		"cloudflare_auto_config":true,
		"cloudflare_connected":true,
		"hosts":["shop.svnmns.com"],
		"domains":[{"host":"shop.svnmns.com","default":true,"state":"AFTER FIRST GO","reason":"pointed here once a deploy of shop is GO"}]
	}`)

	is(t, v1(h, "POST", "/projects/shop/domains", personal, `{"domain":"  Shop.Example.COM "}`, nil), 200, `{
		"default_subdomain":true,
		"default_host":"shop.svnmns.com",
		"cloudflare_auto_config":true,
		"cloudflare_connected":true,
		"hosts":["shop.svnmns.com","shop.example.com"],
		"domains":[
			{"host":"shop.svnmns.com","default":true,"state":"AFTER FIRST GO","reason":"pointed here once a deploy of shop is GO"},
			{"host":"shop.example.com","default":false,"state":"AFTER FIRST GO","reason":"pointed here once a deploy of shop is GO"}
		]
	}`)
	if len(f.Calls()) != 0 || len(docker.Calls()) != 0 {
		t.Errorf("unserved add touched external systems: cf=%v docker=%v", f.Calls(), docker.Ran())
	}

	is(t, v1(h, "PATCH", "/projects/shop/domains", personal, `{"default_subdomain":false}`, nil), 200, `{
		"default_subdomain":false,
		"default_host":"shop.svnmns.com",
		"cloudflare_auto_config":true,
		"cloudflare_connected":true,
		"hosts":["shop.example.com"],
		"domains":[{"host":"shop.example.com","default":false,"state":"AFTER FIRST GO","reason":"pointed here once a deploy of shop is GO"}]
	}`)

	is(t, v1(h, "DELETE", "/projects/shop/domains/shop.example.com", personal, "", nil), 422,
		`{"error":"can't remove last domain while default_subdomain is off"}`)

	is(t, v1(h, "PUT", "/projects/shop/domains", personal, `{"default_subdomain":true,"cloudflare_auto_config":false}`, nil), 200, `{
		"default_subdomain":true,
		"default_host":"shop.svnmns.com",
		"cloudflare_auto_config":false,
		"cloudflare_connected":true,
		"hosts":["shop.svnmns.com","shop.example.com"],
		"domains":[
			{"host":"shop.svnmns.com","default":true,"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"},
			{"host":"shop.example.com","default":false,"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"}
		]
	}`)

	is(t, v1(h, "DELETE", "/projects/shop/domains/shop.example.com", personal, "", nil), 200, `{
		"default_subdomain":true,
		"default_host":"shop.svnmns.com",
		"cloudflare_auto_config":false,
		"cloudflare_connected":true,
		"hosts":["shop.svnmns.com"],
		"domains":[{"host":"shop.svnmns.com","default":true,"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"}]
	}`)

	is(t, v1(h, "GET", "/projects/nope/domains", personal, "", nil), 404, `{"error":"no project nope"}`)
	is(t, v1(h, "DELETE", "/projects/shop/domains/missing.example.com", personal, "", nil), 404, `{"error":"missing.example.com isn't on shop"}`)
	is(t, v1(h, "DELETE", "/projects/shop/domains/shop.svnmns.com", personal, "", nil), 422, `{"error":"shop.svnmns.com is shop's default subdomain; turn default_subdomain off instead"}`)

	for _, body := range []string{`{}`, `{"domain":123}`, `{"domain":"bad host"}`} {
		if w := v1(h, "POST", "/projects/shop/domains", personal, body, nil); w.Code != 422 {
			t.Errorf("POST %s = %d %s, want 422", body, w.Code, w.Body.String())
		}
	}
	for _, body := range []string{``, `{}`, `{"other":true}`, `{"default_subdomain":"true"}`, `{"default_subdomain":null}`, `{"cloudflare_auto_config":1}`} {
		if w := v1(h, "PATCH", "/projects/shop/domains", personal, body, nil); w.Code != 422 {
			t.Errorf("PATCH %s = %d %s, want 422", body, w.Code, w.Body.String())
		}
	}

	deploy(t, a, "shop", 1, "deploy", "in_flight", 1, sha1, "", 0)
	if w := v1(h, "POST", "/projects/shop/domains", personal, `{"domain":"busy.example.com"}`, nil); w.Code != 409 {
		t.Errorf("busy add = %d %s, want 409", w.Code, w.Body.String())
	}
	if w := v1(h, "PATCH", "/projects/shop/domains", personal, `{"cloudflare_auto_config":true}`, nil); w.Code != 409 {
		t.Errorf("busy patch = %d %s, want 409", w.Code, w.Body.String())
	}

	for _, req := range [][2]string{
		{"GET", "/projects/shop/domains"},
		{"POST", "/projects/shop/domains"},
		{"DELETE", "/projects/shop/domains/shop.example.com"},
		{"PATCH", "/projects/shop/domains"},
		{"PUT", "/projects/shop/domains"},
	} {
		is(t, v1(h, req[0], req[1], "", `{}`, nil), 401, `{"error":"the API token is missing, wrong or revoked"}`)
	}
}

func TestV1DomainsServedLiveAndRollback(t *testing.T) {
	a, h, f, docker := v1DomainsWorld(t)
	deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
	docker.On(dockercmdtest.OK(proxyJSON(map[string][]string{"shop-web": {"shop.svnmns.com"}})), "exec", "kamal-proxy", "cat")

	is(t, v1(h, "POST", "/projects/shop/domains", personal, `{"domain":"shop.example.com"}`, nil), 200, `{
		"default_subdomain":true,
		"default_host":"shop.svnmns.com",
		"cloudflare_auto_config":true,
		"cloudflare_connected":true,
		"hosts":["shop.svnmns.com","shop.example.com"],
		"domains":[
			{"host":"shop.svnmns.com","default":true,"state":"DNS OK","reason":null},
			{"host":"shop.example.com","default":false,"state":"DNS OK","reason":null}
		]
	}`)
	if got := names(f.Records("zcom")); got != "shop.example.com" {
		t.Errorf("zcom records = %q, want shop.example.com", got)
	}
	if ran := strings.Join(docker.Ran(), "\n"); !strings.Contains(ran, "--host shop.svnmns.com --host shop.example.com") {
		t.Errorf("kamal-proxy deploy not called with both hosts:\n%s", ran)
	}

	f.Record("zcom", cloudflare.Record{Type: "A", Name: "foreign.example.com", Content: "1.2.3.4"})
	w := v1(h, "POST", "/projects/shop/domains", personal, `{"domain":"foreign.example.com"}`, nil)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "NO-GO") {
		t.Errorf("foreign DNS = %d %s, want 502 NO-GO", w.Code, w.Body.String())
	}

	failDocker := &dockercmdtest.Fake{}
	failDocker.On(dockercmdtest.OK(proxyJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})), "exec", "kamal-proxy", "cat")
	failDocker.On(dockercmdtest.Fail(1, "proxy crashed"), "exec", "kamal-proxy", "kamal-proxy", "deploy")
	a.DockerCLI = failDocker
	h = a.Handler()

	w = v1(h, "POST", "/projects/shop/domains", personal, `{"domain":"rollback.example.com"}`, nil)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "proxy crashed") {
		t.Errorf("proxy fail = %d %s, want 502", w.Code, w.Body.String())
	}
	if got := names(f.Records("zcom")); strings.Contains(got, "rollback.example.com") {
		t.Errorf("created DNS record was not rolled back: %q", got)
	}

	okDocker := &dockercmdtest.Fake{}
	okDocker.On(dockercmdtest.OK(proxyJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})), "exec", "kamal-proxy", "cat")
	a.DockerCLI = okDocker
	h = a.Handler()

	is(t, v1(h, "DELETE", "/projects/shop/domains/shop.example.com", personal, "", nil), 200, `{
		"default_subdomain":true,
		"default_host":"shop.svnmns.com",
		"cloudflare_auto_config":true,
		"cloudflare_connected":true,
		"hosts":["shop.svnmns.com"],
		"domains":[{"host":"shop.svnmns.com","default":true,"state":"DNS OK","reason":null}]
	}`)
	if got := names(f.Records("zcom")); strings.Contains(got, "shop.example.com") {
		t.Errorf("removed domain still in Cloudflare: %q", got)
	}
}

func TestV1DomainsPatchOrdering(t *testing.T) {
	t.Run("turning auto-config off runs before default_subdomain change", func(t *testing.T) {
		a, h, f, docker := v1DomainsWorld(t)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		exec(t, a, `UPDATE projects SET domains = '["shop.example.com"]' WHERE name = 'shop'`)
		f.Record("zbase", cloudflare.Record{Name: "shop.svnmns.com", Content: "tun.cfargotunnel.com", Comment: "managed-by:houston project:shop"})
		docker.On(dockercmdtest.OK(proxyJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})), "exec", "kamal-proxy", "cat")

		w := v1(h, "PATCH", "/projects/shop/domains", personal, `{"default_subdomain":false,"cloudflare_auto_config":false}`, nil)
		if w.Code != 200 {
			t.Fatalf("= %d %s", w.Code, w.Body.String())
		}
		if len(f.Calls()) != 0 {
			t.Errorf("Cloudflare touched when turning auto-config off alongside default_subdomain=false: %v", f.Calls())
		}
		if got := names(f.Records("zbase")); got != "shop.svnmns.com" {
			t.Errorf("default subdomain DNS record was deleted: %q", got)
		}
	})

	t.Run("turning default_subdomain off runs before turning auto-config on", func(t *testing.T) {
		a, h, f, docker := v1DomainsWorld(t)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		exec(t, a, `UPDATE projects SET domains = '["shop.example.com"]', cloudflare_auto_config = 0 WHERE name = 'shop'`)
		docker.On(dockercmdtest.OK(proxyJSON(map[string][]string{"shop-web": {"shop.svnmns.com", "shop.example.com"}})), "exec", "kamal-proxy", "cat")

		w := v1(h, "PATCH", "/projects/shop/domains", personal, `{"default_subdomain":false,"cloudflare_auto_config":true}`, nil)
		if w.Code != 200 {
			t.Fatalf("= %d %s", w.Code, w.Body.String())
		}
		if got := names(f.Records("zbase")); got != "" {
			t.Errorf("disabled default subdomain was pointed in Cloudflare: %q", got)
		}
		if got := names(f.Records("zcom")); got != "shop.example.com" {
			t.Errorf("custom domain was not pointed in Cloudflare: %q", got)
		}
	})

	t.Run("refusing default_subdomain off leaves cloudflare_auto_config unchanged", func(t *testing.T) {
		a, h, f, docker := v1DomainsWorld(t)

		w := v1(h, "PATCH", "/projects/shop/domains", personal, `{"default_subdomain":false,"cloudflare_auto_config":false}`, nil)
		if w.Code != 422 {
			t.Fatalf("= %d %s, want 422", w.Code, w.Body.String())
		}
		p, err := models.New(a.DB.Read).ProjectByName(t.Context(), "shop")
		if err != nil {
			t.Fatal(err)
		}
		if !p.DefaultSubdomain || !p.CloudflareAutoConfig {
			t.Errorf("project mutated on 422: default=%v auto=%v", p.DefaultSubdomain, p.CloudflareAutoConfig)
		}
		if len(f.Calls()) != 0 || len(docker.Calls()) != 0 {
			t.Errorf("external calls on 422: cf=%v docker=%v", f.Calls(), docker.Ran())
		}
	})

	t.Run("Cloudflare failure during simultaneous enable leaves settings and proxy unchanged", func(t *testing.T) {
		a, h, f, docker := v1DomainsWorld(t)
		deploy(t, a, "shop", 1, "deploy", "go", 1, sha1, "", 0)
		exec(t, a, `UPDATE projects SET domains = '["shop.example.com"]', default_subdomain = 0, cloudflare_auto_config = 0 WHERE name = 'shop'`)
		docker.On(dockercmdtest.OK(proxyJSON(map[string][]string{"shop-web": {"shop.example.com"}})), "exec", "kamal-proxy", "cat")
		f.Fail("API down")

		w := v1(h, "PATCH", "/projects/shop/domains", personal, `{"default_subdomain":true,"cloudflare_auto_config":true}`, nil)
		if w.Code != 502 {
			t.Fatalf("= %d %s, want 502", w.Code, w.Body.String())
		}
		p, err := models.New(a.DB.Read).ProjectByName(t.Context(), "shop")
		if err != nil {
			t.Fatal(err)
		}
		if p.DefaultSubdomain || p.CloudflareAutoConfig {
			t.Errorf("project mutated on 502: default=%v auto=%v", p.DefaultSubdomain, p.CloudflareAutoConfig)
		}
		if ran := strings.Join(docker.Ran(), "\n"); strings.Contains(ran, "kamal-proxy deploy") {
			t.Errorf("kamal-proxy mutated on DNS failure:\n%s", ran)
		}
	})
}
