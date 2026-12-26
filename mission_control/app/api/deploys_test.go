package api_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app"
	"github.com/scttymn/houston/mission_control/app/models"
)

func synced(t *testing.T) (*app.App, http.Handler) {
	t.Helper()
	a, h := runnerAPI(t)
	post(h, "POST", "/api/projects/sync", payload(map[string]any{"variables": []any{}}), nil)
	return a, h
}

type started struct {
	ID       int64    `json:"id"`
	Number   int64    `json:"number"`
	Token    string   `json:"token"`
	TookOver *int64   `json:"took_over"`
	Host     string   `json:"host"`
	Hosts    []string `json:"hosts"`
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

func deployRow(t *testing.T, a *app.App, id int64) models.Deploy {
	t.Helper()
	d, err := models.New(a.DB.Read).DeployByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestStartDeploy(t *testing.T) {
	a, h := synced(t)
	first := start(t, h, "shop")
	if first.Number != 1 || len(first.Token) < 40 || first.TookOver != nil {
		t.Errorf("first %+v", first)
	}
	d := deployRow(t, a, first.ID)
	if d.Status != "in_flight" || d.Sha != sha1 || d.Ref != "refs/heads/main" || !d.OwnedBy(first.Token) || d.Generation != 1 || d.Runner != "" {
		t.Errorf("row %+v", d)
	}

	w := post(h, "POST", "/api/projects/shop/deploys", `{"sha":"`+sha1+`","ref":"refs/heads/main"}`, nil)
	heard := d.HeartbeatAt.UTC().Format(time.RFC3339)
	is(t, w, 409, `{"error":"deploy #1 is in flight (last heard from `+heard+`)","number":1}`)

	exec(t, a, `UPDATE deploys SET heartbeat_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute), first.ID)
	stale := deployRow(t, a, first.ID).HeartbeatAt.UTC().Format(time.RFC3339)
	second := start(t, h, "shop")
	if second.Number != 2 || second.TookOver == nil || *second.TookOver != 1 {
		t.Errorf("second %+v", second)
	}

	exec(t, a, `UPDATE deploys SET status = 'go' WHERE id = ?`, second.ID)
	exec(t, a, `UPDATE projects SET data_generation = 3`)
	if d := deployRow(t, a, start(t, h, "shop").ID); d.Generation != 3 {
		t.Errorf("generation %d", d.Generation)
	}
	if old := deployRow(t, a, first.ID); old.Status != "no_go" || !old.FinishedAt.Valid || old.Error != "abandoned: no word from houston deploy since "+stale {
		t.Errorf("the abandoned one %+v", old)
	}
}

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

func TestStartDeployRefuses(t *testing.T) {
	a, h := synced(t)
	is(t, post(h, "POST", "/api/projects/nope/deploys", `{"sha":"`+sha1+`","ref":"main"}`, nil), 404, `{"error":"no project nope; houston deploy syncs it first"}`)
	for body, msg := range map[string]string{
		`{"sha":"abc","ref":"main"}`:                             "Sha must be a full commit SHA (40 lowercase hex characters)",
		`{"sha":"` + sha1 + `"}`:                                 "Ref can't be blank",
		`{"sha":"` + strings.Repeat("A", 40) + `","ref":"main"}`: "Sha must be a full commit SHA (40 lowercase hex characters)",
		`{"ref":"` + strings.Repeat("r", 256) + `"}`:             "Sha must be a full commit SHA (40 lowercase hex characters) and Ref is too long (maximum is 255 characters)",
		`{"sha":7,"ref":["main"]}`:                               "Sha must be a full commit SHA (40 lowercase hex characters) and Ref can't be blank",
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

func TestStartDeployReturnsPostLeaseHostsAndRejectsLeased(t *testing.T) {
	a, h := synced(t)
	exec(t, a, `UPDATE projects SET domains = '["shop.example.com","www.shop.example.com"]', default_subdomain = 0 WHERE name = 'shop'`)

	var lease models.DomainLease
	if err := a.DB.Tx(t.Context(), func(tx *db.Tx) error {
		var ok bool
		var err error
		lease, ok, err = models.AcquireDomainLease(t.Context(), models.New(tx), 1, time.Now())
		if err != nil || !ok {
			t.Fatalf("acquire = %v, %v", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := post(h, "POST", "/api/projects/shop/deploys", `{"sha":"`+sha1+`","ref":"refs/heads/main"}`, nil)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "domains are being updated") {
		t.Fatalf("leased StartDeploy = %d %s, want 409", w.Code, w.Body.String())
	}
	if err := models.ReleaseDomainLease(a.DB, lease); err != nil {
		t.Fatal(err)
	}

	got := start(t, h, "shop")
	if got.Host != "shop.example.com" || !slices.Equal(got.Hosts, []string{"shop.example.com", "www.shop.example.com"}) {
		t.Errorf("StartDeploy hosts = %q %v, want shop.example.com [shop.example.com www.shop.example.com]", got.Host, got.Hosts)
	}
}
