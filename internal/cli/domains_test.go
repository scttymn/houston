package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/scttymn/houston/internal/server"
)

func TestDomainsListAndJSON(t *testing.T) {
	body := `{"default_subdomain":true,"default_host":"shop.svnmns.com","cloudflare_auto_config":true,"cloudflare_connected":true,` +
		`"hosts":["shop.svnmns.com","app.example.com"],` +
		`"domains":[{"host":"shop.svnmns.com","default":true,"state":"WILDCARD","reason":null},` +
		`{"host":"app.example.com","default":false,"state":"DNS PENDING","reason":"nameservers"}]}`
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/projects/shop/domains": func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			io.WriteString(w, body)
		},
	})
	t.Chdir(t.TempDir())

	for _, args := range [][]string{
		{"domains", "--project", "shop"},
		{"domains", "list", "--project", "shop"},
	} {
		code, out, errOut := run(&fakeDocker{}, args...)
		if code != 0 || errOut != "" {
			t.Fatalf("%v: exit %d, stderr %q", args, code, errOut)
		}
		for _, want := range []string{
			"shop.svnmns.com", "default", "WILDCARD",
			"app.example.com", "custom", "DNS PENDING (nameservers)",
			"default-subdomain", "on (shop.svnmns.com)",
			"cloudflare", "auto",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%v lacks %q:\n%s", args, want, out)
			}
		}
	}

	_, path := newProject(t, strings.Replace(phoenix, "name: phoenixapp", "name: shop", 1), nil)
	code, out, errOut := run(&fakeDocker{}, "-f", path, "domains", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("domains --json: exit %d, stderr %q", code, errOut)
	}
	var got server.ProjectDomains
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if !got.DefaultSubdomain || got.DefaultHost != "shop.svnmns.com" || len(got.Domains) != 2 || got.Domains[1].Reason != "nameservers" {
		t.Errorf("decoded JSON = %+v", got)
	}
}

func TestDomainsMutations(t *testing.T) {
	var methods, paths, bodies []string
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/projects/shop/domains": func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			methods = append(methods, r.Method)
			paths = append(paths, r.URL.Path)
			bodies = append(bodies, strings.TrimSpace(string(raw)))
			switch r.Method {
			case http.MethodPost:
				io.WriteString(w, `{"default_subdomain":true,"default_host":"shop.svnmns.com","cloudflare_auto_config":true,"cloudflare_connected":true,"hosts":["shop.svnmns.com","shop.example.com"],"domains":[{"host":"shop.svnmns.com","default":true,"state":"WILDCARD","reason":null},{"host":"shop.example.com","default":false,"state":"DNS OK","reason":null}]}`)
			case http.MethodPatch:
				if strings.Contains(string(raw), `"default_subdomain":false`) {
					io.WriteString(w, `{"default_subdomain":false,"default_host":"shop.svnmns.com","cloudflare_auto_config":true,"cloudflare_connected":true,"hosts":["shop.example.com"],"domains":[{"host":"shop.example.com","default":false,"state":"DNS OK","reason":null}]}`)
					return
				}
				if strings.Contains(string(raw), `"default_subdomain":true`) {
					io.WriteString(w, `{"default_subdomain":true,"default_host":"shop.svnmns.com","cloudflare_auto_config":true,"cloudflare_connected":true,"hosts":["shop.svnmns.com","shop.example.com"],"domains":[{"host":"shop.svnmns.com","default":true,"state":"WILDCARD","reason":null},{"host":"shop.example.com","default":false,"state":"DNS OK","reason":null}]}`)
					return
				}
				if strings.Contains(string(raw), `"cloudflare_auto_config":false`) {
					io.WriteString(w, `{"default_subdomain":false,"default_host":"shop.svnmns.com","cloudflare_auto_config":false,"cloudflare_connected":true,"hosts":["shop.example.com"],"domains":[{"host":"shop.example.com","default":false,"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"}]}`)
					return
				}
				io.WriteString(w, `{"default_subdomain":false,"default_host":"shop.svnmns.com","cloudflare_auto_config":true,"cloudflare_connected":true,"hosts":["shop.example.com"],"domains":[{"host":"shop.example.com","default":false,"state":"DNS OK","reason":null}]}`)
			}
		},
		"/api/v1/projects/shop/domains/shop.example.com": func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method)
			paths = append(paths, r.URL.Path)
			bodies = append(bodies, "")
			io.WriteString(w, `{"default_subdomain":true,"default_host":"shop.svnmns.com","cloudflare_auto_config":true,"cloudflare_connected":true,"hosts":["shop.svnmns.com"],"domains":[{"host":"shop.svnmns.com","default":true,"state":"WILDCARD","reason":null}]}`)
		},
	})
	t.Chdir(t.TempDir())

	code, out, errOut := run(&fakeDocker{}, "domains", "add", "shop.example.com", "--project", "shop")
	if code != 0 || errOut != "" || !strings.Contains(out, "shop.example.com") || !strings.Contains(out, "DNS OK") {
		t.Fatalf("add: exit %d\n%s%s", code, out, errOut)
	}

	code, out, errOut = run(&fakeDocker{}, "domains", "default-subdomain", "off", "--project", "shop")
	if code != 0 || errOut != "" || !strings.Contains(out, "off (shop.svnmns.com)") {
		t.Fatalf("default-subdomain off: exit %d\n%s%s", code, out, errOut)
	}

	code, out, errOut = run(&fakeDocker{}, "domains", "default-subdomain", "on", "--project", "shop", "--json")
	var decoded server.ProjectDomains
	if code != 0 || errOut != "" || json.Unmarshal([]byte(out), &decoded) != nil || !decoded.DefaultSubdomain {
		t.Fatalf("default-subdomain on --json: exit %d\n%s%s", code, out, errOut)
	}

	code, out, errOut = run(&fakeDocker{}, "domains", "cloudflare", "off", "--project", "shop")
	if code != 0 || errOut != "" || !strings.Contains(out, "manual") || !strings.Contains(out, "MANUAL (Cloudflare auto-config is off; manage DNS yourself)") {
		t.Fatalf("cloudflare off: exit %d\n%s%s", code, out, errOut)
	}

	code, out, errOut = run(&fakeDocker{}, "domains", "cloudflare", "on", "--project", "shop")
	if code != 0 || errOut != "" || !strings.Contains(out, "auto") {
		t.Fatalf("cloudflare on: exit %d\n%s%s", code, out, errOut)
	}

	code, out, errOut = run(&fakeDocker{}, "domains", "remove", "shop.example.com", "--project", "shop")
	if code != 0 || errOut != "" || strings.Contains(out, "shop.example.com") || !strings.Contains(out, "shop.svnmns.com") {
		t.Fatalf("remove: exit %d\n%s%s", code, out, errOut)
	}

	want := []string{
		`POST /api/v1/projects/shop/domains {"domain":"shop.example.com"}`,
		`PATCH /api/v1/projects/shop/domains {"default_subdomain":false}`,
		`PATCH /api/v1/projects/shop/domains {"default_subdomain":true}`,
		`PATCH /api/v1/projects/shop/domains {"cloudflare_auto_config":false}`,
		`PATCH /api/v1/projects/shop/domains {"cloudflare_auto_config":true}`,
		`DELETE /api/v1/projects/shop/domains/shop.example.com `,
	}
	for i, w := range want {
		got := methods[i] + " " + paths[i] + " " + bodies[i]
		if got != w {
			t.Errorf("call %d = %q, want %q", i, got, w)
		}
	}
}

func TestDomainsUsageAndServerErrors(t *testing.T) {
	calls := 0
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/projects/shop/domains": func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusBadGateway)
				io.WriteString(w, `{"error":"NO-GO: foreign A record exists"}`)
				return
			}
			w.WriteHeader(http.StatusUnprocessableEntity)
			io.WriteString(w, `{"error":"add a custom domain before turning default_subdomain off"}`)
		},
		"/api/v1/projects/shop/domains/last.example.com": func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusUnprocessableEntity)
			io.WriteString(w, `{"error":"can't remove last domain while default_subdomain is off"}`)
		},
	})
	t.Chdir(t.TempDir())

	for _, args := range [][]string{
		{"domains", "default-subdomain", "yes", "--project", "shop"},
		{"domains", "default-subdomain", "true", "--project", "shop"},
		{"domains", "cloudflare", "no", "--project", "shop"},
		{"domains", "cloudflare", "manual", "--project", "shop"},
	} {
		code, _, errOut := run(&fakeDocker{}, args...)
		if code != exitUsage || !strings.Contains(errOut, "on or off") {
			t.Errorf("%v: exit %d, stderr %q; want exit 2 mentioning on or off", args, code, errOut)
		}
	}
	for _, args := range [][]string{
		{"domains", "add", "--project", "shop"},
		{"domains", "remove", "--project", "shop"},
		{"domains", "default-subdomain", "--project", "shop"},
		{"domains", "cloudflare", "--project", "shop"},
		{"domains"},
	} {
		code, _, errOut := run(&fakeDocker{}, args...)
		if code != exitUsage || errOut == "" {
			t.Errorf("%v: exit %d, stderr %q; want exit 2", args, code, errOut)
		}
	}
	if calls != 0 {
		t.Errorf("usage errors made %d server calls, want 0", calls)
	}

	code, _, errOut := run(&fakeDocker{}, "domains", "list", "--project", "nope")
	if code != exitFailure || !strings.Contains(errOut, "no project nope") {
		t.Errorf("list error: exit %d, stderr %q", code, errOut)
	}
	code, _, errOut = run(&fakeDocker{}, "domains", "add", "foreign.example.com", "--project", "shop")
	if code != exitFailure || !strings.Contains(errOut, "foreign A record exists") {
		t.Errorf("add error: exit %d, stderr %q", code, errOut)
	}
	code, _, errOut = run(&fakeDocker{}, "domains", "default-subdomain", "off", "--project", "shop")
	if code != exitFailure || !strings.Contains(errOut, "add a custom domain before turning default_subdomain off") {
		t.Errorf("default-subdomain error: exit %d, stderr %q", code, errOut)
	}
	code, _, errOut = run(&fakeDocker{}, "domains", "cloudflare", "on", "--project", "shop")
	if code != exitFailure || errOut == "" {
		t.Errorf("cloudflare error: exit %d, stderr %q", code, errOut)
	}
	code, _, errOut = run(&fakeDocker{}, "domains", "remove", "last.example.com", "--project", "shop")
	if code != exitFailure || !strings.Contains(errOut, "can't remove last domain") {
		t.Errorf("remove error: exit %d, stderr %q", code, errOut)
	}
}
