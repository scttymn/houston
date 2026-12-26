package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/houston/mission_control/app"
	"github.com/scttymn/houston/mission_control/app/models"
)

// synced is the runner API with shop synced, and its handler.
func synced(t *testing.T) (*app.App, http.Handler) {
	t.Helper()
	a, h := runnerAPI(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}}), nil)
	return a, h
}

// started is a deploy start's answer.
type started struct {
	ID       int64  `json:"id"`
	Number   int64  `json:"number"`
	Token    string `json:"token"`
	TookOver *int64 `json:"took_over"`
}

func start(t *testing.T, h http.Handler, project string) started {
	t.Helper()
	w := post(h, "POST", "/api/projects/"+project+"/deploys", `{"sha":"`+sha1+`","ref":"refs/heads/main"}`, nil)
	var s started
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != 201 {
		t.Fatalf("start = %d %s", w.Code, w.Body.String())
	}
	return s
}

func startWithHosts(t *testing.T, h http.Handler, project string, defaultSubdomain bool, domains []string) started {
	t.Helper()
	if domains == nil {
		domains = []string{}
	}
	body, _ := json.Marshal(map[string]any{"sha": sha1, "ref": "refs/heads/main", "default_subdomain": defaultSubdomain, "domains": domains})
	w := post(h, "POST", "/api/projects/"+project+"/deploys", string(body), nil)
	var s started
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != 201 {
		t.Fatalf("startWithHosts = %d %s", w.Code, w.Body.String())
	}
	return s
}

func startWithDefault(t *testing.T, h http.Handler, project string, defaultSubdomain bool) started {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"sha": sha1, "ref": "refs/heads/main", "default_subdomain": defaultSubdomain})
	w := post(h, "POST", "/api/projects/"+project+"/deploys", string(body), nil)
	var s started
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != 201 {
		t.Fatalf("startWithDefault = %d %s", w.Code, w.Body.String())
	}
	return s
}

func deployRow(t *testing.T, a *app.App, id int64) models.Deploy {
	t.Helper()
	d, err := models.New(a.DB.Read).DeployByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// houston deploy starts the project's next deploy and holds its token; a
// live one is in the way (409 with its number), a silent one is taken over.
func TestStartDeploy(t *testing.T) {
	a, h := synced(t)
	first := start(t, h, "shop")
	if first.Number != 1 || len(first.Token) < 40 || first.TookOver != nil {
		t.Errorf("first %+v", first)
	}
	d := deployRow(t, a, first.ID)
	if d.Status != "in_flight" || d.Sha != sha1 || d.Ref != "refs/heads/main" || !d.OwnedBy(first.Token) || d.Generation != 1 || d.Runner != "" || d.DefaultSubdomain.Valid {
		t.Errorf("row %+v", d)
	}

	w := post(h, "POST", "/api/projects/shop/deploys", `{"sha":"`+sha1+`","ref":"refs/heads/main"}`, nil)
	heard := d.HeartbeatAt.UTC().Format(time.RFC3339)
	is(t, w, 409, `{"error":"deploy #1 is in flight (last heard from `+heard+`)","number":1}`)

	exec(t, a, `UPDATE deploys SET heartbeat_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute), first.ID)
	stale := deployRow(t, a, first.ID).HeartbeatAt.UTC().Format(time.RFC3339)
	second := startWithDefault(t, h, "shop", false)
	if second.Number != 2 || second.TookOver == nil || *second.TookOver != 1 {
		t.Errorf("second %+v", second)
	}
	if d2 := deployRow(t, a, second.ID); !d2.DefaultSubdomainOff() {
		t.Errorf("second default_subdomain = %+v, want 0 (off)", d2.DefaultSubdomain)
	}

	// A deploy builds the generation that serves.
	exec(t, a, `UPDATE deploys SET status = 'go' WHERE id = ?`, second.ID)
	exec(t, a, `UPDATE projects SET data_generation = 3`)
	if d := deployRow(t, a, startWithDefault(t, h, "shop", true).ID); d.Generation != 3 || !d.DefaultSubdomainOn() {
		t.Errorf("generation %d, default_subdomain %+v", d.Generation, d.DefaultSubdomain)
	}
	if old := deployRow(t, a, first.ID); old.Status != "no_go" || !old.FinishedAt.Valid || old.Error != "abandoned: no word from houston deploy since "+stale {
		t.Errorf("the abandoned one %+v", old)
	}
}

// A silent deploy that already switched traffic is finished GO, not abandoned
// NO-GO: the new version is serving.
func TestStartDeployAbandonsSwitchedAsGo(t *testing.T) {
	a, h := synced(t)
	first := start(t, h, "shop")
	report(h, first.ID, first.Token, `{"step":"Clean up"}`)
	if d := deployRow(t, a, first.ID); !d.SwitchedAt.Valid {
		t.Fatal("Clean up left switched_at empty")
	}
	exec(t, a, `UPDATE deploys SET heartbeat_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute), first.ID)
	stale := deployRow(t, a, first.ID).HeartbeatAt.UTC().Format(time.RFC3339)
	second := start(t, h, "shop")
	if second.TookOver == nil || *second.TookOver != first.Number {
		t.Errorf("second %+v", second)
	}
	old := deployRow(t, a, first.ID)
	if old.Status != "go" || !old.FinishedAt.Valid || old.Error != "no word from houston deploy since "+stale+" after traffic had switched; the new version is serving" {
		t.Errorf("the switched one %+v", old)
	}
}

// A silent restore that already switched traffic is also finished GO.
func TestStartDeployAbandonsSwitchedRestoreAsGo(t *testing.T) {
	a, h := synced(t)
	id := deploy(t, a, "shop", 2, "restore", "in_flight", 2, sha1, "rt", 0)
	report(h, id, "rt", `{"step":"Clean up"}`)
	exec(t, a, `UPDATE deploys SET heartbeat_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute), id)
	second := start(t, h, "shop")
	if second.TookOver == nil || *second.TookOver != 2 {
		t.Errorf("second %+v", second)
	}
	if d := deployRow(t, a, id); d.Status != "go" || !strings.Contains(d.Error, "after traffic had switched") {
		t.Errorf("the switched restore %+v", d)
	}
}

// A deploy starts only for a synced project, with a full commit and a ref,
// and not while the registry is cleaned.
func TestStartDeployRefuses(t *testing.T) {
	a, h := synced(t)
	is(t, post(h, "POST", "/api/projects/nope/deploys", `{"sha":"`+sha1+`","ref":"main"}`, nil), 404, `{"error":"no project nope; houston deploy syncs it first"}`)
	for body, msg := range map[string]string{
		`{"sha":"abc","ref":"main"}`:                                   "Sha must be a full commit SHA (40 lowercase hex characters)",
		`{"sha":"` + sha1 + `"}`:                                       "Ref can't be blank",
		`{"sha":"` + strings.Repeat("A", 40) + `","ref":"main"}`:       "Sha must be a full commit SHA (40 lowercase hex characters)",
		`{"ref":"` + strings.Repeat("r", 256) + `"}`:                   "Sha must be a full commit SHA (40 lowercase hex characters) and Ref is too long (maximum is 255 characters)",
		`{"sha":7,"ref":["main"]}`:                                     "Sha must be a full commit SHA (40 lowercase hex characters) and Ref can't be blank",
		`{"sha":"` + sha1 + `","ref":"main","default_subdomain":"no"}`: "default_subdomain must be true or false",
		`{"sha":"` + sha1 + `","ref":"main","domains":["BAD"]}`:        "domains must be a list of lowercase hostnames",
		`{"sha":"` + sha1 + `","ref":"main","domains":"shop.com"}`:     "domains must be a list of lowercase hostnames",
	} {
		is(t, post(h, "POST", "/api/projects/shop/deploys", body, nil), 422, `{"error":`+jsonString(msg)+`}`)
	}
	exec(t, a, `UPDATE installations SET registry_cleanup_since = ?`, time.Now().Add(-10*time.Minute))
	is(t, post(h, "POST", "/api/projects/shop/deploys", `{"sha":"`+sha1+`","ref":"main"}`, nil), 409, `{"error":"Houston is cleaning its registry; try again in a minute"}`)
	exec(t, a, `UPDATE installations SET registry_cleanup_since = ?`, time.Now().Add(-31*time.Minute))
	start(t, h, "shop")
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
