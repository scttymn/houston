package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// remoteServer answers /api/v1 like Mission Control, one handler per path.
func remoteServer(t *testing.T, routes map[string]func(w http.ResponseWriter, r *http.Request)) {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := routes[r.URL.Path]; ok {
			h(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"no project nope"}`)
	}))
	t.Cleanup(s.Close)
	t.Setenv("HOUSTON_SERVER", s.URL)
	t.Setenv("HOUSTON_API_TOKEN", "hou_x")
	t.Setenv("HOME", t.TempDir())
}

func respond(body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }
}

const garageJSON = `{"name":"garage","status":"go","running_sha":"4be21c0aa11b2c3d4e5f60718293a4b5c6d7e8f9","host":"garage.svnmns.com",
	"domains":{"equipping.com":{"state":"DNS PENDING","reason":"nameservers"}},"repo_url":"git@forgejo:h/garage.git","branch":"main",
	"webhook_verified":true,"services":["app","db"],"deploy_rule":{"on":"commit","branch":"main"},
	"secrets":[{"name":"RAILS_MASTER_KEY","required":true,"set":true}],
	"last_deploy":{"number":7,"status":"go","sha":"4be21c0aa11b2c3d4e5f60718293a4b5c6d7e8f9","ref":"refs/heads/main","duration":108}}`

func TestStatus(t *testing.T) {
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/me":              respond(`{"token":"laptop","server":"svnmns.com","version":"v0.1.0"}`),
		"/api/v1/projects":        respond(`{"projects":[` + garageJSON + `,{"name":"fresh","status":"standby","host":"fresh.svnmns.com","domains":{}}]}`),
		"/api/v1/projects/garage": respond(garageJSON),
	})
	t.Chdir(t.TempDir()) // no compose.yml here

	code, out, errOut := run(&fakeDocker{}, "status")
	if code != 0 || !strings.Contains(out, "garage") || !strings.Contains(out, "fresh") || !strings.Contains(out, "STANDBY") {
		t.Errorf("all projects: exit %d\n%s%s", code, out, errOut)
	}

	code, out, _ = run(&fakeDocker{}, "status", "--project", "garage")
	for _, want := range []string{"GO", "4be21c0", "garage.svnmns.com", "equipping.com: DNS PENDING", "#7", "Every commit to main"} {
		if !strings.Contains(out, want) {
			t.Errorf("status --project garage lacks %q:\n%s", want, out)
		}
	}

	_, path := newProject(t, strings.Replace(phoenix, "name: phoenixapp", "name: garage", 1), nil)
	code, out, _ = run(&fakeDocker{}, "-f", path, "status", "--json")
	var got map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got["name"] != "garage" {
		t.Errorf("--json from the compose name: exit %d\n%s", code, out)
	}
}

// The server's version (docs/plans/releases.md, row 3): first, before the
// projects, from /api/v1/me.
func TestStatusPrintsServerVersion(t *testing.T) {
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/me":       respond(`{"token":"laptop","server":"svnmns.com","version":"v0.1.0"}`),
		"/api/v1/projects": respond(`{"projects":[` + garageJSON + `]}`),
	})
	t.Chdir(t.TempDir())

	code, out, errOut := run(&fakeDocker{}, "status")
	first, _, _ := strings.Cut(out, "\n")
	if code != 0 || first != "Houston v0.1.0 at svnmns.com" || !strings.Contains(out, "garage") {
		t.Errorf("status: exit %d\n%s%s", code, out, errOut)
	}

	// A newer release (docs/plans/update-available.md): said on the same line.
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/me":       respond(`{"token":"laptop","server":"svnmns.com","version":"v0.1.0","latest":"v0.1.1"}`),
		"/api/v1/projects": respond(`{"projects":[]}`),
	})
	_, out, _ = run(&fakeDocker{}, "status")
	if first, _, _ := strings.Cut(out, "\n"); first != "Houston v0.1.0 at svnmns.com (v0.1.1 available)" {
		t.Errorf("status with a newer release:\n%s", out)
	}
}

func TestDeploysFollow(t *testing.T) {
	polls := []string{
		`{"number":8,"status":"queued","sha":"` + strings.Repeat("c", 40) + `","ref":"refs/heads/main","log":"","log_next":0}`,
		`{"number":8,"status":"in_flight","sha":"` + strings.Repeat("c", 40) + `","ref":"refs/heads/main","step":"Test","log":"testing\n","log_next":8}`,
		`{"number":8,"status":"in_flight","sha":"` + strings.Repeat("c", 40) + `","ref":"refs/heads/main","step":"Build","log":"building\n","log_next":17}`,
		`{"number":8,"status":"no_go","sha":"` + strings.Repeat("c", 40) + `","ref":"refs/heads/main","error":"release hook failed (exit 3)","log":"","log_next":17}`,
	}
	var n atomic.Int32
	var froms []string
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/projects/garage/deploys/8": func(w http.ResponseWriter, r *http.Request) {
			froms = append(froms, r.URL.Query().Get("log_from"))
			i := min(int(n.Add(1))-1, len(polls)-1)
			io.WriteString(w, polls[i])
		},
	})
	followEvery = time.Millisecond

	code, out, errOut := run(&fakeDocker{}, "deploys", "show", "8", "--project", "garage", "--follow")
	if code != 1 {
		t.Errorf("exit %d, want 1 (NO-GO)\n%s", code, errOut)
	}
	if !strings.Contains(out, "testing\nbuilding\n") || strings.Count(out, "testing") != 1 {
		t.Errorf("each log byte once, in order:\n%s", out)
	}
	if !strings.Contains(out+errOut, "NO-GO") || !strings.Contains(out+errOut, "release hook failed (exit 3)") {
		t.Errorf("the result and its reason:\n%s%s", out, errOut)
	}
	if strings.Join(froms, ",") != "0,0,8,17" {
		t.Errorf("log_from sequence = %v", froms)
	}

	n.Store(3)
	polls[3] = strings.Replace(strings.Replace(polls[3], `"no_go"`, `"go"`, 1), `"error":"release hook failed (exit 3)",`, "", 1)
	if code, _, _ := run(&fakeDocker{}, "deploys", "show", "8", "--project", "garage", "--follow"); code != 0 {
		t.Errorf("GO: exit %d, want 0", code)
	}
}

func TestProjectResolution(t *testing.T) {
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){})
	t.Chdir(t.TempDir())
	code, _, errOut := run(&fakeDocker{}, "deploys")
	if code != exitUsage || !strings.Contains(errOut, "--project") {
		t.Errorf("no project anywhere: exit %d, %q", code, errOut)
	}
	_, path := newProject(t, strings.Replace(phoenix, "health: /health", "health: health", 1), nil)
	code, _, errOut = run(&fakeDocker{}, "-f", path, "deploys")
	if code != exitUsage || !strings.Contains(errOut, "x-houston.health") {
		t.Errorf("broken compose: exit %d, %q", code, errOut)
	}
}

// docs/plans/app-stats.md, row 8.
func TestStatusPrintsStats(t *testing.T) {
	stats := `,"stats":{"cpu_cores":0.15,"cpu_limit":3,"memory_bytes":419430400,"memory_limit":1610612736,"disk_bytes":1500000000,"sampled_at":"2026-09-26T12:00:00Z"}`
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/projects/garage": respond(strings.TrimSuffix(garageJSON, "}") + stats + "}"),
	})
	t.Chdir(t.TempDir())
	_, out, _ := run(&fakeDocker{}, "status", "--project", "garage")
	if !strings.Contains(out, "usage     CPU 0.15 cores of 3 (5%) · MEM 400 MB of 1.5 GB (26%) · DISK 1.4 GB\n") {
		t.Errorf("with limits:\n%s", out)
	}

	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/projects/garage": respond(strings.TrimSuffix(garageJSON, "}") + `,"stats":{"cpu_cores":0.03,"memory_bytes":12582912,"disk_bytes":0,"sampled_at":"2026-09-26T12:00:00Z"}}`),
	})
	_, out, _ = run(&fakeDocker{}, "status", "--project", "garage")
	if !strings.Contains(out, "usage     CPU 0.03 cores · MEM 12 MB · DISK 0 B\n") {
		t.Errorf("without limits:\n%s", out)
	}

	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){"/api/v1/projects/garage": respond(garageJSON)})
	if _, out, _ = run(&fakeDocker{}, "status", "--project", "garage"); strings.Contains(out, "usage") {
		t.Errorf("nothing sampled:\n%s", out)
	}
}

func TestStatusDefaultSubdomainOff(t *testing.T) {
	customJSON := `{"name":"custom","status":"go","running_sha":"4be21c0aa11b2c3d4e5f60718293a4b5c6d7e8f9","host":null,
		"hostnames":["www.custom.example.com","custom.example.com"],
		"domains":{"custom.example.com":{"state":"DNS OK","reason":null}},
		"deploy_rule":{"on":"commit","branch":"main"}}`
	fallbackJSON := `{"name":"legacy","status":"standby","host":null,"domains":{"z.example.com":{"state":"AFTER FIRST GO"},"a.example.com":{"state":"AFTER FIRST GO"}}}`
	emptyJSON := `{"name":"bare","status":"standby","host":null,"domains":{}}`
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/me":              respond(`{"token":"laptop","server":"svnmns.com","version":"v0.1.0"}`),
		"/api/v1/projects":        respond(`{"projects":[` + customJSON + `,` + fallbackJSON + `,` + emptyJSON + `]}`),
		"/api/v1/projects/custom": respond(customJSON),
	})
	t.Chdir(t.TempDir())

	code, out, errOut := run(&fakeDocker{}, "status")
	if code != 0 {
		t.Fatalf("status exit %d: %s", code, errOut)
	}
	for _, want := range []string{"www.custom.example.com", "a.example.com", "bare"} {
		if !strings.Contains(out, want) {
			t.Errorf("status list missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "—") {
		t.Errorf("status list missing em-dash fallback for bare:\n%s", out)
	}

	code, out, errOut = run(&fakeDocker{}, "status", "--project", "custom")
	if code != 0 {
		t.Fatalf("status --project exit %d: %s", code, errOut)
	}
	if strings.Contains(out, "host      ") {
		t.Errorf("status --project printed host line when host is null:\n%s", out)
	}
	wantDomains := "domain    custom.example.com: DNS OK\ndomain    www.custom.example.com\n"
	if !strings.Contains(out, wantDomains) {
		t.Errorf("status --project domains not sorted/formatted:\n%s\nwant substring:\n%s", out, wantDomains)
	}

	retiringJSON := `{"name":"shop","status":"hold","running_sha":"4be21c0aa11b2c3d4e5f60718293a4b5c6d7e8f9","host":"shop.svnmns.com",
		"hostnames":["shop.svnmns.com","shop.example.com"],
		"domains":{"shop.example.com":{"state":"DNS OK","reason":null}},
		"deploy_rule":{"on":"commit","branch":"main"}}`
	remoteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/me":            respond(`{"token":"laptop","server":"svnmns.com","version":"v0.1.0"}`),
		"/api/v1/projects":      respond(`{"projects":[` + retiringJSON + `]}`),
		"/api/v1/projects/shop": respond(retiringJSON),
	})
	code, out, errOut = run(&fakeDocker{}, "status")
	if code != 0 || !strings.Contains(out, "shop.svnmns.com") {
		t.Errorf("status list with retiring host: exit %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = run(&fakeDocker{}, "status", "--project", "shop")
	if code != 0 || !strings.Contains(out, "host      shop.svnmns.com\n") || !strings.Contains(out, "domain    shop.example.com: DNS OK\n") {
		t.Errorf("status --project with retiring host: exit %d\n%s%s", code, out, errOut)
	}
}
