package models_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/test"
)

func saveWithBase(t *testing.T, d *db.DB, fields, base string) (models.SaveResult, error) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(fields), &raw); err != nil {
		t.Fatal(err)
	}
	s, errs := models.ParseSync(raw)
	if errs != nil {
		t.Fatal(errs)
	}
	var res models.SaveResult
	err := d.Tx(context.Background(), func(tx *db.Tx) (err error) {
		res, err = s.Save(context.Background(), tx, base, time.Now())
		return err
	})
	return res, err
}

func save(t *testing.T, d *db.DB, fields string) models.Project {
	t.Helper()
	res, err := saveWithBase(t, d, fields, "")
	if err != nil {
		t.Fatal(err)
	}
	return res.Project
}

const shop = `{"name":"shop","app_service":"web","services":["web","db"],"domains":[],"variables":[],"health":"/up","port":3000}`

func TestSyncSaveInitialSeedAndDecoupling(t *testing.T) {
	d := test.DB(t)

	res, err := saveWithBase(t, d, `{"name":"shop","app_service":"web","services":["web"],"domains":["shop.example.com","shop.example.com","www.shop.example.com"],"default_subdomain":false,"variables":[],"health":"/up","port":3000}`, "svnmns.com")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || res.IgnoredComposeDomains || res.Project.DefaultSubdomain ||
		!slices.Equal(res.Project.Domains.V, []string{"shop.example.com", "www.shop.example.com"}) ||
		res.Project.DomainStates.V["shop.example.com"].State != "AFTER FIRST GO" ||
		res.Project.DomainStates.V["www.shop.example.com"].State != "AFTER FIRST GO" {
		t.Fatalf("created = %+v", res)
	}

	if _, err := d.Write.Exec(`UPDATE projects SET domains = '["kept.example.com"]', default_subdomain = 1, cloudflare_auto_config = 0, domain_states = '{"kept.example.com":{"state":"MANUAL","reason":"custom"}}' WHERE name = 'shop'`); err != nil {
		t.Fatal(err)
	}
	res2, err := saveWithBase(t, d, `{"name":"shop","app_service":"web","services":["web"],"domains":["ignored.example.com"],"default_subdomain":false,"variables":[],"health":"/up","port":4000}`, "svnmns.com")
	if err != nil {
		t.Fatal(err)
	}
	if res2.Created || !res2.IgnoredComposeDomains || res2.Project.Port != 4000 ||
		!slices.Equal(res2.Project.Domains.V, []string{"kept.example.com"}) ||
		!res2.Project.DefaultSubdomain || res2.Project.CloudflareAutoConfig ||
		res2.Project.DomainStates.V["kept.example.com"].State != "MANUAL" {
		t.Errorf("re-sync mutated domains = %+v", res2)
	}

	res3, err := saveWithBase(t, d, `{"name":"shop","app_service":"web","services":["web"],"domains":[],"variables":[],"health":"/up","port":4001}`, "svnmns.com")
	if err != nil {
		t.Fatal(err)
	}
	if res3.IgnoredComposeDomains || !slices.Equal(res3.Project.Domains.V, []string{"kept.example.com"}) {
		t.Errorf("empty compose re-sync = %+v", res3)
	}

	res4, err := saveWithBase(t, d, `{"name":"legacy","app_service":"web","services":["web"],"domains":["legacy.svnmns.com","legacy.example.com"],"variables":[],"health":"/up","port":3000}`, "svnmns.com")
	if err != nil {
		t.Fatalf("legacy compose listing own default subdomain failed: %v", err)
	}
	if !res4.Created || !res4.Project.DefaultSubdomain || !slices.Equal(res4.Project.Domains.V, []string{"legacy.example.com"}) {
		t.Errorf("legacy seed = %+v, want default_subdomain=true and duplicate own host dropped", res4)
	}

	res5, err := saveWithBase(t, d, `{"name":"onlyown","app_service":"web","services":["web"],"domains":["onlyown.svnmns.com"],"default_subdomain":true,"variables":[],"health":"/up","port":3000}`, "svnmns.com")
	if err != nil {
		t.Fatalf("explicit default_subdomain=true listing own default subdomain failed: %v", err)
	}
	if !res5.Created || !res5.Project.DefaultSubdomain || len(res5.Project.Domains.V) != 0 {
		t.Errorf("onlyown seed = %+v", res5)
	}
}

func TestSyncSaveInitialSeedRefusals(t *testing.T) {
	d := test.DB(t)
	if _, err := saveWithBase(t, d, `{"name":"shop","app_service":"web","services":["web"],"domains":["shop.example.com"],"variables":[],"health":"/up","port":3000}`, "svnmns.com"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, body, wantSubstr string
	}{
		{"own default host when default_subdomain false", `{"name":"blog","app_service":"web","services":["web"],"domains":["blog.svnmns.com"],"default_subdomain":false,"variables":[],"health":"/up","port":3000}`, "default"},
		{"reserved admin", `{"name":"blog","app_service":"web","services":["web"],"domains":["admin.svnmns.com"],"variables":[],"health":"/up","port":3000}`, "reserved"},
		{"reserved hooks", `{"name":"blog","app_service":"web","services":["web"],"domains":["hooks.svnmns.com"],"variables":[],"health":"/up","port":3000}`, "reserved"},
		{"collides custom", `{"name":"blog","app_service":"web","services":["web"],"domains":["shop.example.com"],"variables":[],"health":"/up","port":3000}`, "shop.example.com already belongs to project shop"},
		{"collides default", `{"name":"blog","app_service":"web","services":["web"],"domains":["shop.svnmns.com"],"variables":[],"health":"/up","port":3000}`, "shop.svnmns.com already belongs to project shop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := saveWithBase(t, d, tc.body, "svnmns.com")
			var refused models.Refused
			if !errors.As(err, &refused) || !strings.Contains(refused.Msg, tc.wantSubstr) {
				t.Errorf("err = %v, want Refused containing %q", err, tc.wantSubstr)
			}
		})
	}

	falseVal := false
	err := d.Tx(context.Background(), func(tx *db.Tx) error {
		_, err := (models.Sync{Name: "empty", AppService: "web", Services: []string{"web"}, DefaultSubdomain: &falseVal, Health: "/up", Port: 3000, DeployRule: json.RawMessage(`{}`)}).Save(context.Background(), tx, "svnmns.com", time.Now())
		return err
	})
	var refused models.Refused
	if !errors.As(err, &refused) {
		t.Errorf("default_subdomain=false with empty domains = %v, want Refused", err)
	}
}

func TestCatchUp(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	p := save(t, d, shop)
	if _, err := d.Write.Exec(`UPDATE projects SET domains = '["kept.example.com"]', domain_states = '{"kept.example.com":{"state":"DNS OK"}}' WHERE id = ?`, p.ID); err != nil {
		t.Fatal(err)
	}
	kept := strings.Replace(strings.Replace(strings.Replace(shop, `"port":3000`, `"port":4000`, 1), `["web","db"]`, `["web","db","cache"]`, 1), `"domains":[]`, `"domains":["old.example.com"]`, 1)
	d.Write.Exec(`INSERT INTO deploys (project_id, number, kind, status, generation, sha, ref, heartbeat_at, sync_payload)
		VALUES (?, 2, 'restore', 'no_go', 2, 'abc', 'refs/restore/x', ?, ?)`, p.ID, time.Now(), kept)

	adopted, adoptErr, err := models.CatchUp(ctx, d, p, 2, "abc", time.Now())
	if err != nil || adoptErr != nil || adopted == nil || adopted.Project.Port != 4000 {
		t.Fatalf("= %+v, %v, %v", adopted, adoptErr, err)
	}
	if !slices.Equal(adopted.Project.Domains.V, []string{"kept.example.com"}) || adopted.Project.DomainStates.V["kept.example.com"].State != "DNS OK" {
		t.Errorf("Adopt touched domains: %+v", adopted.Project)
	}
	var port, generation int
	d.Read.QueryRow(`SELECT port, data_generation FROM projects WHERE id = ?`, p.ID).Scan(&port, &generation)
	var names string
	d.Read.QueryRow(`SELECT group_concat(name, ' ') FROM (SELECT name FROM project_hosts WHERE project_id = ? ORDER BY name)`, p.ID).Scan(&names)
	if port != 4000 || generation != 2 || names != "shop shop-cache-g2 shop-db-g2" {
		t.Errorf("port %d, generation %d, names %q", port, generation, names)
	}

	if adopted, _, err := models.CatchUp(ctx, d, p, 2, "abc", time.Now()); adopted != nil || err != nil {
		t.Errorf("again: %+v %v", adopted, err)
	}

	other := save(t, d, strings.Replace(strings.Replace(shop, `"shop"`, `"other"`, 1), `["web","db"]`, `["web"]`, 1))
	d.Write.Exec(`INSERT INTO project_hosts (project_id, name) VALUES (?, 'shop-db-g3')`, other.ID)
	d.Write.Exec(`INSERT INTO deploys (project_id, number, kind, status, generation, sha, ref, heartbeat_at, sync_payload)
		VALUES (?, 3, 'restore', 'no_go', 3, 'def', 'refs/restore/y', ?, ?)`, p.ID, time.Now(), kept)
	adopted, adoptErr, err = models.CatchUp(ctx, d, p, 3, "def", time.Now())
	d.Read.QueryRow(`SELECT data_generation FROM projects WHERE id = ?`, p.ID).Scan(&generation)
	if err != nil || adopted != nil || adoptErr == nil || !strings.Contains(adoptErr.Error(), "shop-db-g3 belongs to project other") || generation != 3 {
		t.Errorf("a clash: %+v, %v, %v, generation %d", adopted, adoptErr, err, generation)
	}
	d.Read.QueryRow(`SELECT group_concat(name, ' ') FROM (SELECT name FROM project_hosts WHERE project_id = ? ORDER BY name)`, p.ID).Scan(&names)
	if names != "shop shop-cache-g2 shop-db-g2" {
		t.Errorf("the failed adopt left names %q", names)
	}
}
