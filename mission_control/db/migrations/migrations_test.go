package migrations_test

import (
	"context"
	"os"
	"testing"

	"github.com/scttymn/gantry/testkit"

	"github.com/scttymn/houston/mission_control/db/migrations"
	"github.com/scttymn/houston/mission_control/test"
)

func TestMigrations(t *testing.T) {
	testkit.Migrations(t, testkit.DB(t, nil), migrations.Files, migrations.Table)
}

func TestSchemaIsCurrent(t *testing.T) {
	d := test.DB(t)
	got, err := d.Schema(context.Background(), migrations.Table)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile("../schema.sql")
	if string(want) != got {
		t.Fatal("db/schema.sql isn't what the migrations make: run gantry db migrate")
	}
}

func TestMigration00012BackfillsDNSInitialized(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := migrations.Rollback(ctx, d, 2); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO projects (id, name, app_service, services, health, port) VALUES
			(1, 'served-go', 'web', '["web"]', '/up', 3000),
			(2, 'served-switched', 'web', '["web"]', '/up', 3000),
			(3, 'unserved', 'web', '["web"]', '/up', 3000)`,
		`INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at) VALUES (1, 1, 'go', 'aaa', 'main', CURRENT_TIMESTAMP)`,
		`INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at, switched_at) VALUES (2, 1, 'in_flight', 'bbb', 'main', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at) VALUES (3, 1, 'no_go', 'ccc', 'main', CURRENT_TIMESTAMP)`,
	} {
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := migrations.Up(ctx, d); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.Read.QueryRow(`SELECT group_concat(name || ':' || dns_initialized || ':' || domain_lease_token, ',') FROM (SELECT name, dns_initialized, domain_lease_token FROM projects ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	want := "served-go:1:,served-switched:1:,unserved:0:"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestMigration00012BackfillsHandedOverDomains(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := migrations.Rollback(ctx, d, 2); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES
			(1, 'shop', 'web', '["web"]', '["shop.example.com","keep.example.com"]', '{"shop.example.com":{"state":"DNS OK"},"keep.example.com":{"state":"DNS OK"}}', '/up', 3000),
			(2, 'store', 'web', '["web"]', '["shop.example.com"]', '{}', '/up', 3000),
			(3, 'blog', 'web', '["web"]', '["blog.example.com"]', '{"blog.example.com":{"state":"DNS OK"}}', '/up', 3000),
			(4, 'blog2', 'web', '["web"]', '[]', '{}', '/up', 3000)`,
		`INSERT INTO project_copies (id, project_id, from_project_id, from_name, to_name, sha, requested_by, status, handed_over, handed_over_at, undone_at) VALUES
			(1, 2, 1, 'shop', 'store', 'aaa', 'admin', 'go', '["shop.example.com"]', CURRENT_TIMESTAMP, NULL),
			(2, 4, 3, 'blog', 'blog2', 'bbb', 'admin', 'go', '["blog.example.com"]', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
	} {
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := migrations.Up(ctx, d); err != nil {
		t.Fatal(err)
	}
	var shopDomains, shopStates, blogDomains string
	if err := d.Read.QueryRow(`SELECT domains, domain_states FROM projects WHERE id = 1`).Scan(&shopDomains, &shopStates); err != nil {
		t.Fatal(err)
	}
	if err := d.Read.QueryRow(`SELECT domains FROM projects WHERE id = 3`).Scan(&blogDomains); err != nil {
		t.Fatal(err)
	}
	if shopDomains != `["keep.example.com"]` {
		t.Errorf("shop domains = %s, want [\"keep.example.com\"]", shopDomains)
	}
	if shopStates != `{"keep.example.com":{"state":"DNS OK"}}` {
		t.Errorf("shop domain_states = %s, want only keep.example.com", shopStates)
	}
	if blogDomains != `["blog.example.com"]` {
		t.Errorf("undone copy source blog domains = %s, want [\"blog.example.com\"]", blogDomains)
	}
}

func TestMigration00012KeepsDomainsOfDeletedCopy(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := migrations.Rollback(ctx, d, 2); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES
			(1, 'shop', 'web', '["web"]', '["shop.example.com","keep.example.com"]', '{"shop.example.com":{"state":"DNS OK"},"keep.example.com":{"state":"DNS OK"}}', '/up', 3000),
			(2, 'mixed', 'web', '["web"]', '["moved.example.com","reclaimed.example.com"]', '{"moved.example.com":{"state":"DNS OK"},"reclaimed.example.com":{"state":"DNS OK"}}', '/up', 3000),
			(3, 'mixed-live', 'web', '["web"]', '["moved.example.com"]', '{}', '/up', 3000)`,
		`INSERT INTO project_copies (id, project_id, from_project_id, from_name, to_name, sha, requested_by, status, handed_over, handed_over_at, undone_at) VALUES
			(1, NULL, 1, 'shop', 'store', 'aaa', 'admin', 'go', '["shop.example.com"]', CURRENT_TIMESTAMP, NULL),
			(2, NULL, 2, 'mixed', 'mixed-old', 'bbb', 'admin', 'go', '["reclaimed.example.com"]', CURRENT_TIMESTAMP, NULL),
			(3, 3, 2, 'mixed', 'mixed-live', 'ccc', 'admin', 'go', '["moved.example.com"]', CURRENT_TIMESTAMP, NULL)`,
	} {
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := migrations.Up(ctx, d); err != nil {
		t.Fatal(err)
	}
	var shopDomains, shopStates, mixedDomains, mixedStates string
	if err := d.Read.QueryRow(`SELECT domains, domain_states FROM projects WHERE id = 1`).Scan(&shopDomains, &shopStates); err != nil {
		t.Fatal(err)
	}
	if err := d.Read.QueryRow(`SELECT domains, domain_states FROM projects WHERE id = 2`).Scan(&mixedDomains, &mixedStates); err != nil {
		t.Fatal(err)
	}
	if shopDomains != `["shop.example.com","keep.example.com"]` {
		t.Errorf("deleted copy source shop domains = %s, want [\"shop.example.com\",\"keep.example.com\"]", shopDomains)
	}
	if shopStates != `{"shop.example.com":{"state":"DNS OK"},"keep.example.com":{"state":"DNS OK"}}` {
		t.Errorf("deleted copy source shop domain_states = %s, want both states kept", shopStates)
	}
	if mixedDomains != `["reclaimed.example.com"]` {
		t.Errorf("mixed source domains = %s, want [\"reclaimed.example.com\"]", mixedDomains)
	}
	if mixedStates != `{"reclaimed.example.com":{"state":"DNS OK"}}` {
		t.Errorf("mixed source domain_states = %s, want only reclaimed.example.com", mixedStates)
	}
}

func TestMigration00012KeepsReclaimedDomainOfLiveCopy(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := migrations.Rollback(ctx, d, 2); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO installations (id, base_domain) VALUES (1, 'svnmns.com')`,
		`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES
			(1, 'shop', 'web', '["web"]', '["example.com","still.example.com"]', '{"example.com":{"state":"DNS OK"},"still.example.com":{"state":"DNS OK"}}', '/up', 3000),
			(2, 'store', 'web', '["web"]', '["still.example.com","other.com"]', '{}', '/up', 3000),
			(3, 'reclaimed-only', 'web', '["web"]', '["reclaimed.example.com"]', '{"reclaimed.example.com":{"state":"DNS OK"}}', '/up', 3000),
			(4, 'reclaimed-copy', 'web', '["web"]', '["other.example.com"]', '{}', '/up', 3000),
			(5, 'blog', 'web', '["web"]', '["blog2.svnmns.com","keep.example.com"]', '{"blog2.svnmns.com":{"state":"DNS OK"},"keep.example.com":{"state":"DNS OK"}}', '/up', 3000),
			(6, 'blog2', 'web', '["web"]', '[]', '{}', '/up', 3000)`,
		`INSERT INTO project_copies (id, project_id, from_project_id, from_name, to_name, sha, requested_by, status, handed_over, handed_over_at, undone_at) VALUES
			(1, 2, 1, 'shop', 'store', 'aaa', 'admin', 'go', '["example.com","still.example.com"]', CURRENT_TIMESTAMP, NULL),
			(2, 4, 3, 'reclaimed-only', 'reclaimed-copy', 'bbb', 'admin', 'go', '["reclaimed.example.com"]', CURRENT_TIMESTAMP, NULL),
			(3, 6, 5, 'blog', 'blog2', 'ccc', 'admin', 'go', '["blog2.svnmns.com"]', CURRENT_TIMESTAMP, NULL)`,
	} {
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := migrations.Up(ctx, d); err != nil {
		t.Fatal(err)
	}
	var shopDomains, shopStates, reclaimedDomains, reclaimedStates, blogDomains, blogStates string
	if err := d.Read.QueryRow(`SELECT domains, domain_states FROM projects WHERE id = 1`).Scan(&shopDomains, &shopStates); err != nil {
		t.Fatal(err)
	}
	if err := d.Read.QueryRow(`SELECT domains, domain_states FROM projects WHERE id = 3`).Scan(&reclaimedDomains, &reclaimedStates); err != nil {
		t.Fatal(err)
	}
	if err := d.Read.QueryRow(`SELECT domains, domain_states FROM projects WHERE id = 5`).Scan(&blogDomains, &blogStates); err != nil {
		t.Fatal(err)
	}
	if shopDomains != `["example.com"]` {
		t.Errorf("shop domains = %s, want [\"example.com\"]", shopDomains)
	}
	if shopStates != `{"example.com":{"state":"DNS OK"}}` {
		t.Errorf("shop domain_states = %s, want only example.com", shopStates)
	}
	if reclaimedDomains != `["reclaimed.example.com"]` {
		t.Errorf("reclaimed-only domains = %s, want [\"reclaimed.example.com\"]", reclaimedDomains)
	}
	if reclaimedStates != `{"reclaimed.example.com":{"state":"DNS OK"}}` {
		t.Errorf("reclaimed-only domain_states = %s, want reclaimed.example.com kept", reclaimedStates)
	}
	if blogDomains != `["keep.example.com"]` {
		t.Errorf("blog domains = %s, want [\"keep.example.com\"] (blog2 still owns blog2.svnmns.com via default_subdomain)", blogDomains)
	}
	if blogStates != `{"keep.example.com":{"state":"DNS OK"}}` {
		t.Errorf("blog domain_states = %s, want only keep.example.com", blogStates)
	}
}

func TestMigration00012BackfillsChainedCopyWithDeletedMiddle(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := migrations.Rollback(ctx, d, 2); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO installations (id, base_domain) VALUES (1, 'svnmns.com')`,
		`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES
			(1, 'shop', 'web', '["web"]', '["example.com","keep.example.com"]', '{"example.com":{"state":"DNS OK"},"keep.example.com":{"state":"DNS OK"}}', '/up', 3000),
			(3, 'mart', 'web', '["web"]', '["example.com"]', '{}', '/up', 3000),
			(4, 'reclaim-src', 'web', '["web"]', '["reclaimed.com"]', '{"reclaimed.com":{"state":"DNS OK"}}', '/up', 3000),
			(6, 'reclaim-end', 'web', '["web"]', '["other.com"]', '{}', '/up', 3000),
			(7, 'dead-src', 'web', '["web"]', '["only-dead.com"]', '{"only-dead.com":{"state":"DNS OK"}}', '/up', 3000),
			(8, 'undone-src', 'web', '["web"]', '["undone.com"]', '{"undone.com":{"state":"DNS OK"}}', '/up', 3000),
			(10, 'undone-end', 'web', '["web"]', '["undone.com"]', '{}', '/up', 3000),
			(11, 'other-host-src', 'web', '["web"]', '["first.com"]', '{"first.com":{"state":"DNS OK"}}', '/up', 3000),
			(13, 'other-host-end', 'web', '["web"]', '["first.com","second.com"]', '{}', '/up', 3000),
			(14, 'default-src', 'web', '["web"]', '["default-end.svnmns.com","keep-default.com"]', '{"default-end.svnmns.com":{"state":"DNS OK"},"keep-default.com":{"state":"DNS OK"}}', '/up', 3000),
			(16, 'default-end', 'web', '["web"]', '[]', '{}', '/up', 3000)`,
		`INSERT INTO project_copies (id, project_id, from_project_id, from_name, to_name, sha, requested_by, status, handed_over, handed_over_at, undone_at) VALUES
			(1, NULL, 1, 'shop', 'store', 'aaa', 'admin', 'go', '["example.com"]', CURRENT_TIMESTAMP, NULL),
			(2, 3, NULL, 'store', 'mart', 'bbb', 'admin', 'go', '["example.com"]', CURRENT_TIMESTAMP, NULL),
			(3, NULL, 4, 'reclaim-src', 'reclaim-mid', 'aaa', 'admin', 'go', '["reclaimed.com"]', CURRENT_TIMESTAMP, NULL),
			(4, 6, NULL, 'reclaim-mid', 'reclaim-end', 'bbb', 'admin', 'go', '["reclaimed.com"]', CURRENT_TIMESTAMP, NULL),
			(5, NULL, 7, 'dead-src', 'dead-mid', 'aaa', 'admin', 'go', '["only-dead.com"]', CURRENT_TIMESTAMP, NULL),
			(6, NULL, NULL, 'dead-mid', 'dead-end', 'bbb', 'admin', 'go', '["only-dead.com"]', CURRENT_TIMESTAMP, NULL),
			(7, NULL, 8, 'undone-src', 'undone-mid', 'aaa', 'admin', 'go', '["undone.com"]', CURRENT_TIMESTAMP, NULL),
			(8, 10, NULL, 'undone-mid', 'undone-end', 'bbb', 'admin', 'go', '["undone.com"]', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
			(9, NULL, 11, 'other-host-src', 'other-host-mid', 'aaa', 'admin', 'go', '["first.com"]', CURRENT_TIMESTAMP, NULL),
			(10, 13, NULL, 'other-host-mid', 'other-host-end', 'bbb', 'admin', 'go', '["second.com"]', CURRENT_TIMESTAMP, NULL),
			(11, NULL, 14, 'default-src', 'default-mid', 'aaa', 'admin', 'go', '["default-end.svnmns.com"]', CURRENT_TIMESTAMP, NULL),
			(12, 16, NULL, 'default-mid', 'default-end', 'bbb', 'admin', 'go', '["default-end.svnmns.com"]', CURRENT_TIMESTAMP, NULL)`,
	} {
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := migrations.Up(ctx, d); err != nil {
		t.Fatal(err)
	}
	check := func(id int, wantDomains, wantStates string) {
		t.Helper()
		var gotDomains, gotStates string
		if err := d.Read.QueryRow(`SELECT domains, domain_states FROM projects WHERE id = ?`, id).Scan(&gotDomains, &gotStates); err != nil {
			t.Fatal(err)
		}
		if gotDomains != wantDomains {
			t.Errorf("project %d domains = %s, want %s", id, gotDomains, wantDomains)
		}
		if wantStates != "" && gotStates != wantStates {
			t.Errorf("project %d domain_states = %s, want %s", id, gotStates, wantStates)
		}
	}
	check(1, `["keep.example.com"]`, `{"keep.example.com":{"state":"DNS OK"}}`)
	check(3, `["example.com"]`, "")
	check(4, `["reclaimed.com"]`, `{"reclaimed.com":{"state":"DNS OK"}}`)
	check(7, `["only-dead.com"]`, `{"only-dead.com":{"state":"DNS OK"}}`)
	check(8, `["undone.com"]`, `{"undone.com":{"state":"DNS OK"}}`)
	check(11, `["first.com"]`, `{"first.com":{"state":"DNS OK"}}`)
	check(14, `["keep-default.com"]`, `{"keep-default.com":{"state":"DNS OK"}}`)
}

func TestMigration00012UsesSourceDeployEvidence(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := migrations.Rollback(ctx, d, 2); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO installations (id, base_domain) VALUES (1, 'svnmns.com')`,
		`INSERT INTO projects (id, name, app_service, services, domains, domain_states, health, port) VALUES
			(1, 'reclaim-nogo-src', 'web', '["web"]', '["rnogo.com","keep-rnogo.com"]', '{"rnogo.com":{"state":"DNS OK"},"keep-rnogo.com":{"state":"DNS OK"}}', '/up', 3000),
			(2, 'reclaim-nogo-copy', 'web', '["web"]', '["rnogo.com"]', '{}', '/up', 3000),
			(3, 'reclaim-inflight-src', 'web', '["web"]', '["rinflight.com","keep-rinflight.com"]', '{"rinflight.com":{"state":"DNS OK"},"keep-rinflight.com":{"state":"DNS OK"}}', '/up', 3000),
			(4, 'reclaim-inflight-copy', 'web', '["web"]', '["rinflight.com"]', '{}', '/up', 3000),
			(5, 'reclaim-queued-src', 'web', '["web"]', '["rqueued.com","keep-rqueued.com"]', '{"rqueued.com":{"state":"DNS OK"},"keep-rqueued.com":{"state":"DNS OK"}}', '/up', 3000),
			(6, 'reclaim-queued-copy', 'web', '["web"]', '["rqueued.com"]', '{}', '/up', 3000),
			(7, 'reclaim-hold-src', 'web', '["web"]', '["rhold.com","keep-rhold.com"]', '{"rhold.com":{"state":"DNS OK"},"keep-rhold.com":{"state":"DNS OK"}}', '/up', 3000),
			(8, 'reclaim-hold-copy', 'web', '["web"]', '["rhold.com"]', '{}', '/up', 3000),
			(9, 'reclaim-legacy-src', 'web', '["web"]', '["rlegacy.com","keep-rlegacy.com"]', '{"rlegacy.com":{"state":"DNS OK"},"keep-rlegacy.com":{"state":"DNS OK"}}', '/up', 3000),
			(10, 'reclaim-legacy-copy', 'web', '["web"]', '["rlegacy.com"]', '{}', '/up', 3000),
			(11, 'reclaim-switched-src', 'web', '["web"]', '["rswitched.com","keep-rswitched.com"]', '{"rswitched.com":{"state":"DNS OK"},"keep-rswitched.com":{"state":"DNS OK"}}', '/up', 3000),
			(12, 'reclaim-switched-copy', 'web', '["web"]', '["rswitched.com"]', '{}', '/up', 3000),
			(13, 'healthy-nogo-src', 'web', '["web"]', '["hnogo.com","keep-hnogo.com"]', '{"hnogo.com":{"state":"DNS OK"},"keep-hnogo.com":{"state":"DNS OK"}}', '/up', 3000),
			(14, 'healthy-nogo-copy', 'web', '["web"]', '["hnogo.com"]', '{}', '/up', 3000),
			(15, 'healthy-hold-src', 'web', '["web"]', '["hhold.com","keep-hhold.com"]', '{"hhold.com":{"state":"DNS OK"},"keep-hhold.com":{"state":"DNS OK"}}', '/up', 3000),
			(16, 'healthy-hold-copy', 'web', '["web"]', '["hhold.com"]', '{}', '/up', 3000),
			(17, 'healthy-restore-src', 'web', '["web"]', '["hrestore.com","keep-hrestore.com"]', '{"hrestore.com":{"state":"DNS OK"},"keep-hrestore.com":{"state":"DNS OK"}}', '/up', 3000),
			(18, 'healthy-restore-copy', 'web', '["web"]', '["hrestore.com"]', '{}', '/up', 3000),
			(19, 'copy-nogo-after-handover-src', 'web', '["web"]', '["switched.com","keep-switched.com"]', '{"switched.com":{"state":"DNS OK"},"keep-switched.com":{"state":"DNS OK"}}', '/up', 3000),
			(20, 'copy-nogo-after-handover-copy', 'web', '["web"]', '["switched.com"]', '{}', '/up', 3000),
			(21, 'retaken-by-copy-src', 'web', '["web"]', '["retaken.com","keep-retaken.com"]', '{"retaken.com":{"state":"DNS OK"},"keep-retaken.com":{"state":"DNS OK"}}', '/up', 3000),
			(22, 'retaken-by-copy', 'web', '["web"]', '["retaken.com"]', '{}', '/up', 3000),
			(23, 'def-src', 'web', '["web"]', '["def-copy.svnmns.com","keep-def.com"]', '{"def-copy.svnmns.com":{"state":"DNS OK"},"keep-def.com":{"state":"DNS OK"}}', '/up', 3000),
			(24, 'def-copy', 'web', '["web"]', '[]', '{}', '/up', 3000),
			(25, 'catchup-src', 'web', '["web"]', '["catchup.com","keep-catchup.com"]', '{"catchup.com":{"state":"DNS OK"},"keep-catchup.com":{"state":"DNS OK"}}', '/up', 3000),
			(26, 'catchup-copy', 'web', '["web"]', '["catchup.com"]', '{}', '/up', 3000),
			(27, 'equal-ts-src', 'web', '["web"]', '["equalts.com","keep-equalts.com"]', '{"equalts.com":{"state":"DNS OK"},"keep-equalts.com":{"state":"DNS OK"}}', '/up', 3000),
			(28, 'equal-ts-copy', 'web', '["web"]', '["equalts.com"]', '{}', '/up', 3000),
			(29, 'chain-mid-drop-src', 'web', '["web"]', '["cmid-drop.com","keep-cmid-drop.com"]', '{"cmid-drop.com":{"state":"DNS OK"},"keep-cmid-drop.com":{"state":"DNS OK"}}', '/up', 3000),
			(30, 'chain-mid-drop-mid', 'web', '["web"]', '["cmid-drop.com"]', '{"cmid-drop.com":{"state":"DNS OK"}}', '/up', 3000),
			(31, 'chain-mid-drop-end', 'web', '["web"]', '["other.com"]', '{}', '/up', 3000),
			(32, 'chain-mid-nogo-src', 'web', '["web"]', '["cmid-nogo.com","keep-cmid-nogo.com"]', '{"cmid-nogo.com":{"state":"DNS OK"},"keep-cmid-nogo.com":{"state":"DNS OK"}}', '/up', 3000),
			(33, 'chain-mid-nogo-mid', 'web', '["web"]', '["cmid-nogo.com"]', '{"cmid-nogo.com":{"state":"DNS OK"}}', '/up', 3000),
			(34, 'chain-mid-nogo-end', 'web', '["web"]', '["cmid-nogo.com"]', '{}', '/up', 3000),
			(35, 'chain-end-failed-src', 'web', '["web"]', '["cend-fail.com","keep-cend-fail.com"]', '{"cend-fail.com":{"state":"DNS OK"},"keep-cend-fail.com":{"state":"DNS OK"}}', '/up', 3000),
			(36, 'chain-end-failed-mid', 'web', '["web"]', '["cend-fail.com","mid-keep-cf.com"]', '{"cend-fail.com":{"state":"DNS OK"},"mid-keep-cf.com":{"state":"DNS OK"}}', '/up', 3000),
			(37, 'chain-end-failed-end', 'web', '["web"]', '["cend-fail.com"]', '{}', '/up', 3000),
			(38, 'chain-src-reclaim-delmid-src', 'web', '["web"]', '["cdelmid.com","keep-cdelmid.com"]', '{"cdelmid.com":{"state":"DNS OK"},"keep-cdelmid.com":{"state":"DNS OK"}}', '/up', 3000),
			(40, 'chain-src-reclaim-delmid-end', 'web', '["web"]', '["cdelmid.com"]', '{}', '/up', 3000),
			(41, 'chain-src-reclaim-livemid-src', 'web', '["web"]', '["clivemid.com","keep-clivemid.com"]', '{"clivemid.com":{"state":"DNS OK"},"keep-clivemid.com":{"state":"DNS OK"}}', '/up', 3000),
			(42, 'chain-src-reclaim-livemid-mid', 'web', '["web"]', '["clivemid.com","mid-keep-lm.com"]', '{"clivemid.com":{"state":"DNS OK"},"mid-keep-lm.com":{"state":"DNS OK"}}', '/up', 3000),
			(43, 'chain-src-reclaim-livemid-end', 'web', '["web"]', '["clivemid.com"]', '{}', '/up', 3000),
			(44, 'chain-ok-src', 'web', '["web"]', '["chain-ok.com","keep-co.com"]', '{"chain-ok.com":{"state":"DNS OK"},"keep-co.com":{"state":"DNS OK"}}', '/up', 3000),
			(45, 'chain-ok-mid', 'web', '["web"]', '["chain-ok.com","mid-keep.com"]', '{"chain-ok.com":{"state":"DNS OK"},"mid-keep.com":{"state":"DNS OK"}}', '/up', 3000),
			(46, 'chain-ok-end', 'web', '["web"]', '["chain-ok.com"]', '{}', '/up', 3000)`,
		`INSERT INTO project_copies (id, project_id, from_project_id, from_name, to_name, sha, requested_by, status, handed_over, handed_over_at, undone_at) VALUES
			(1, 2, 1, 'reclaim-nogo-src', 'reclaim-nogo-copy', 'aaa', 'admin', 'go', '["rnogo.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(2, 4, 3, 'reclaim-inflight-src', 'reclaim-inflight-copy', 'aaa', 'admin', 'go', '["rinflight.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(3, 6, 5, 'reclaim-queued-src', 'reclaim-queued-copy', 'aaa', 'admin', 'go', '["rqueued.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(4, 8, 7, 'reclaim-hold-src', 'reclaim-hold-copy', 'aaa', 'admin', 'go', '["rhold.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(5, 10, 9, 'reclaim-legacy-src', 'reclaim-legacy-copy', 'aaa', 'admin', 'go', '["rlegacy.com"]', '2026-01-01 00:02:00.000000', NULL),
			(6, 12, 11, 'reclaim-switched-src', 'reclaim-switched-copy', 'aaa', 'admin', 'go', '["rswitched.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(7, 14, 13, 'healthy-nogo-src', 'healthy-nogo-copy', 'aaa', 'admin', 'go', '["hnogo.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(8, 16, 15, 'healthy-hold-src', 'healthy-hold-copy', 'aaa', 'admin', 'go', '["hhold.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(9, 18, 17, 'healthy-restore-src', 'healthy-restore-copy', 'aaa', 'admin', 'go', '["hrestore.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(10, 20, 19, 'copy-nogo-after-handover-src', 'copy-nogo-after-handover-copy', 'aaa', 'admin', 'no_go', '["switched.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(11, 22, 21, 'retaken-by-copy-src', 'retaken-by-copy', 'aaa', 'admin', 'go', '["retaken.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(12, 24, 23, 'def-src', 'def-copy', 'aaa', 'admin', 'go', '["def-copy.svnmns.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(13, 26, 25, 'catchup-src', 'catchup-copy', 'aaa', 'admin', 'go', '["catchup.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(14, 28, 27, 'equal-ts-src', 'equal-ts-copy', 'aaa', 'admin', 'go', '["equalts.com"]', '2026-01-01 00:02:00', NULL),
			(15, 30, 29, 'chain-mid-drop-src', 'chain-mid-drop-mid', 'aaa', 'admin', 'go', '["cmid-drop.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(16, 31, 30, 'chain-mid-drop-mid', 'chain-mid-drop-end', 'bbb', 'admin', 'go', '["cmid-drop.com"]', '2026-01-01 00:03:00+00:00', NULL),
			(17, 33, 32, 'chain-mid-nogo-src', 'chain-mid-nogo-mid', 'aaa', 'admin', 'go', '["cmid-nogo.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(18, 34, 33, 'chain-mid-nogo-mid', 'chain-mid-nogo-end', 'bbb', 'admin', 'go', '["cmid-nogo.com"]', '2026-01-01 00:03:00+00:00', NULL),
			(19, 36, 35, 'chain-end-failed-src', 'chain-end-failed-mid', 'aaa', 'admin', 'go', '["cend-fail.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(20, 37, 36, 'chain-end-failed-mid', 'chain-end-failed-end', 'bbb', 'admin', 'go', '["cend-fail.com"]', '2026-01-01 00:03:00+00:00', NULL),
			(21, NULL, 38, 'chain-src-reclaim-delmid-src', 'chain-src-reclaim-delmid-mid', 'aaa', 'admin', 'go', '["cdelmid.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(22, 40, NULL, 'chain-src-reclaim-delmid-mid', 'chain-src-reclaim-delmid-end', 'bbb', 'admin', 'go', '["cdelmid.com"]', '2026-01-01 00:03:00+00:00', NULL),
			(23, 42, 41, 'chain-src-reclaim-livemid-src', 'chain-src-reclaim-livemid-mid', 'aaa', 'admin', 'go', '["clivemid.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(24, 43, 42, 'chain-src-reclaim-livemid-mid', 'chain-src-reclaim-livemid-end', 'bbb', 'admin', 'go', '["clivemid.com"]', '2026-01-01 00:03:00+00:00', NULL),
			(25, 45, 44, 'chain-ok-src', 'chain-ok-mid', 'aaa', 'admin', 'go', '["chain-ok.com"]', '2026-01-01 00:02:00+00:00', NULL),
			(26, 46, 45, 'chain-ok-mid', 'chain-ok-end', 'bbb', 'admin', 'go', '["chain-ok.com"]', '2026-01-01 00:03:00+00:00', NULL)`,
		`INSERT INTO deploys (project_id, number, kind, status, sha, ref, heartbeat_at, switched_at, finished_at, created_at) VALUES
			(1, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(2, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(2, 2, 'deploy', 'go', 'b2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:03:00+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:50'),
			(1, 2, 'deploy', 'go', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(2, 3, 'deploy', 'no_go', 'b3', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:05:00+00:00', '2026-01-01 00:04:50'),
			(3, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(4, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(4, 2, 'deploy', 'go', 'b2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:03:00+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:50'),
			(3, 2, 'deploy', 'go', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(4, 3, 'deploy', 'in_flight', 'b3', 'main', CURRENT_TIMESTAMP, NULL, NULL, '2026-01-01 00:04:50'),
			(5, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(6, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(6, 2, 'deploy', 'go', 'b2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:03:00+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:50'),
			(5, 2, 'deploy', 'go', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(6, 3, 'deploy', 'queued', 'b3', 'main', CURRENT_TIMESTAMP, NULL, NULL, '2026-01-01 00:04:50'),
			(7, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(8, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(8, 2, 'deploy', 'go', 'b2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:03:00+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:50'),
			(7, 2, 'deploy', 'go', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(8, 3, 'deploy', 'no_go', 'b3', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:05:00+00:00', '2026-01-01 00:04:50'),
			(8, 4, 'deploy', 'hold', 'b4', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:06:00+00:00', '2026-01-01 00:05:50'),
			(9, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:01:05.000000', '2026-01-01 00:00:50'),
			(10, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:02:05.000000', '2026-01-01 00:01:30'),
			(10, 2, 'deploy', 'go', 'b2', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:03:05.000000', '2026-01-01 00:02:50'),
			(9, 2, 'deploy', 'go', 'a2', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:04:05.000000', '2026-01-01 00:03:50'),
			(10, 3, 'deploy', 'no_go', 'b3', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:05:00.000000', '2026-01-01 00:04:50'),
			(11, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(12, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(12, 2, 'deploy', 'go', 'b2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:03:00+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:50'),
			(11, 2, 'deploy', 'in_flight', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', NULL, '2026-01-01 00:03:50'),
			(12, 3, 'deploy', 'no_go', 'b3', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:05:00+00:00', '2026-01-01 00:04:50'),
			(13, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(14, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(14, 2, 'deploy', 'no_go', 'b2', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:03:00+00:00', '2026-01-01 00:02:50'),
			(15, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(16, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(16, 2, 'deploy', 'hold', 'b2', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:03:00+00:00', '2026-01-01 00:02:50'),
			(17, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(18, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(18, 2, 'restore', 'no_go', 'b2', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:03:00+00:00', '2026-01-01 00:02:50'),
			(19, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(20, 1, 'copy', 'no_go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(21, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(22, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(22, 2, 'deploy', 'go', 'b2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:03:00+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:50'),
			(21, 2, 'deploy', 'go', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(22, 3, 'deploy', 'go', 'b3', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:05:00+00:00', '2026-01-01 00:05:05+00:00', '2026-01-01 00:04:50'),
			(22, 4, 'deploy', 'no_go', 'b4', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:06:00+00:00', '2026-01-01 00:05:50'),
			(23, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(24, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(23, 2, 'deploy', 'go', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(24, 2, 'deploy', 'no_go', 'b2', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:05:00+00:00', '2026-01-01 00:04:50'),
			(25, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:00:30+00:00', '2026-01-01 00:00:35+00:00', '2026-01-01 00:00:20'),
			(25, 2, 'restore', 'no_go', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:05:00+00:00', '2026-01-01 00:01:30+00:00', '2026-01-01 00:01:00'),
			(26, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:40'),
			(27, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:02:00+00:00', '2026-01-01 00:02:00+00:00', '2026-01-01 00:01:50'),
			(28, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:40'),
			(29, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(30, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(31, 1, 'copy', 'go', 'c1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:02:55+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:30'),
			(31, 2, 'deploy', 'go', 'c2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(30, 2, 'deploy', 'go', 'b2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:05:00+00:00', '2026-01-01 00:05:05+00:00', '2026-01-01 00:04:50'),
			(32, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(33, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(34, 1, 'copy', 'go', 'c1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:02:55+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:30'),
			(34, 2, 'deploy', 'go', 'c2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(33, 2, 'deploy', 'go', 'b2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:05:00+00:00', '2026-01-01 00:05:05+00:00', '2026-01-01 00:04:50'),
			(34, 3, 'deploy', 'no_go', 'c3', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:06:00+00:00', '2026-01-01 00:05:50'),
			(35, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(36, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(37, 1, 'copy', 'go', 'c1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:02:55+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:30'),
			(37, 2, 'deploy', 'no_go', 'c2', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:04:00+00:00', '2026-01-01 00:03:50'),
			(38, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(40, 1, 'copy', 'go', 'c1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:02:55+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:30'),
			(40, 2, 'deploy', 'go', 'c2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(38, 2, 'deploy', 'go', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:05:00+00:00', '2026-01-01 00:05:05+00:00', '2026-01-01 00:04:50'),
			(40, 3, 'deploy', 'no_go', 'c3', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:06:00+00:00', '2026-01-01 00:05:50'),
			(41, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(42, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(43, 1, 'copy', 'go', 'c1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:02:55+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:30'),
			(43, 2, 'deploy', 'go', 'c2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50'),
			(41, 2, 'deploy', 'go', 'a2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:05:00+00:00', '2026-01-01 00:05:05+00:00', '2026-01-01 00:04:50'),
			(43, 3, 'deploy', 'no_go', 'c3', 'main', CURRENT_TIMESTAMP, NULL, '2026-01-01 00:06:00+00:00', '2026-01-01 00:05:50'),
			(44, 1, 'deploy', 'go', 'a1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:00+00:00', '2026-01-01 00:01:05+00:00', '2026-01-01 00:00:50'),
			(45, 1, 'copy', 'go', 'b1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:01:55+00:00', '2026-01-01 00:02:05+00:00', '2026-01-01 00:01:30'),
			(46, 1, 'copy', 'go', 'c1', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:02:55+00:00', '2026-01-01 00:03:05+00:00', '2026-01-01 00:02:30'),
			(46, 2, 'deploy', 'go', 'c2', 'main', CURRENT_TIMESTAMP, '2026-01-01 00:04:00+00:00', '2026-01-01 00:04:05+00:00', '2026-01-01 00:03:50')`,
	} {
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := migrations.Up(ctx, d); err != nil {
		t.Fatal(err)
	}
	check := func(id int, wantDomains, wantStates string) {
		t.Helper()
		var gotDomains, gotStates string
		if err := d.Read.QueryRow(`SELECT domains, domain_states FROM projects WHERE id = ?`, id).Scan(&gotDomains, &gotStates); err != nil {
			t.Fatal(err)
		}
		if gotDomains != wantDomains {
			t.Errorf("project %d domains = %s, want %s", id, gotDomains, wantDomains)
		}
		if wantStates != "" && gotStates != wantStates {
			t.Errorf("project %d domain_states = %s, want %s", id, gotStates, wantStates)
		}
	}
	check(1, `["rnogo.com","keep-rnogo.com"]`, `{"rnogo.com":{"state":"DNS OK"},"keep-rnogo.com":{"state":"DNS OK"}}`)
	check(3, `["rinflight.com","keep-rinflight.com"]`, `{"rinflight.com":{"state":"DNS OK"},"keep-rinflight.com":{"state":"DNS OK"}}`)
	check(5, `["rqueued.com","keep-rqueued.com"]`, `{"rqueued.com":{"state":"DNS OK"},"keep-rqueued.com":{"state":"DNS OK"}}`)
	check(7, `["rhold.com","keep-rhold.com"]`, `{"rhold.com":{"state":"DNS OK"},"keep-rhold.com":{"state":"DNS OK"}}`)
	check(9, `["rlegacy.com","keep-rlegacy.com"]`, `{"rlegacy.com":{"state":"DNS OK"},"keep-rlegacy.com":{"state":"DNS OK"}}`)
	check(11, `["rswitched.com","keep-rswitched.com"]`, `{"rswitched.com":{"state":"DNS OK"},"keep-rswitched.com":{"state":"DNS OK"}}`)
	check(13, `["keep-hnogo.com"]`, `{"keep-hnogo.com":{"state":"DNS OK"}}`)
	check(15, `["keep-hhold.com"]`, `{"keep-hhold.com":{"state":"DNS OK"}}`)
	check(17, `["keep-hrestore.com"]`, `{"keep-hrestore.com":{"state":"DNS OK"}}`)
	check(19, `["keep-switched.com"]`, `{"keep-switched.com":{"state":"DNS OK"}}`)
	check(21, `["keep-retaken.com"]`, `{"keep-retaken.com":{"state":"DNS OK"}}`)
	check(23, `["keep-def.com"]`, `{"keep-def.com":{"state":"DNS OK"}}`)
	check(25, `["keep-catchup.com"]`, `{"keep-catchup.com":{"state":"DNS OK"}}`)
	check(27, `["keep-equalts.com"]`, `{"keep-equalts.com":{"state":"DNS OK"}}`)
	check(29, `["keep-cmid-drop.com"]`, `{"keep-cmid-drop.com":{"state":"DNS OK"}}`)
	check(30, `["cmid-drop.com"]`, `{"cmid-drop.com":{"state":"DNS OK"}}`)
	check(32, `["keep-cmid-nogo.com"]`, `{"keep-cmid-nogo.com":{"state":"DNS OK"}}`)
	check(33, `["cmid-nogo.com"]`, `{"cmid-nogo.com":{"state":"DNS OK"}}`)
	check(35, `["keep-cend-fail.com"]`, `{"keep-cend-fail.com":{"state":"DNS OK"}}`)
	check(36, `["mid-keep-cf.com"]`, `{"mid-keep-cf.com":{"state":"DNS OK"}}`)
	check(37, `["cend-fail.com"]`, "")
	check(38, `["cdelmid.com","keep-cdelmid.com"]`, `{"cdelmid.com":{"state":"DNS OK"},"keep-cdelmid.com":{"state":"DNS OK"}}`)
	check(41, `["clivemid.com","keep-clivemid.com"]`, `{"clivemid.com":{"state":"DNS OK"},"keep-clivemid.com":{"state":"DNS OK"}}`)
	check(42, `["mid-keep-lm.com"]`, `{"mid-keep-lm.com":{"state":"DNS OK"}}`)
	check(44, `["keep-co.com"]`, `{"keep-co.com":{"state":"DNS OK"}}`)
	check(45, `["mid-keep.com"]`, `{"mid-keep.com":{"state":"DNS OK"}}`)
	check(46, `["chain-ok.com"]`, "")
}

func TestMigration00013MovesEmailsToIdentities(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := migrations.Rollback(ctx, d, 1); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	signIn := func(table string) (got string) {
		t.Helper()
		if err := d.Read.QueryRow(`SELECT group_concat(email_address || ':' || password_digest) FROM ` + table).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	exec(`INSERT INTO users (id, email_address, password_digest) VALUES (1, 'one@example.com', 'first')`)
	exec(`INSERT INTO sessions (user_id, token_digest, created_at, last_seen_at) VALUES (1, 'digest', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`)
	if err := migrations.Up(ctx, d); err != nil {
		t.Fatal(err)
	}
	if got := signIn("auth_identities"); got != "one@example.com:first" {
		t.Errorf("after the move: %q", got)
	}
	signedIn := func(when string) {
		t.Helper()
		var sessions int
		if err := d.Read.QueryRow(`SELECT count(*) FROM sessions WHERE user_id = 1 AND token_digest = 'digest'`).Scan(&sessions); err != nil || sessions != 1 {
			t.Errorf("%s: %d sessions kept, want 1 (%v)", when, sessions, err)
		}
	}
	signedIn("after the move")
	exec(`UPDATE users SET password_digest = 'second' WHERE id = 1`)
	if _, err := migrations.Rollback(ctx, d, 1); err != nil {
		t.Fatal(err)
	}
	if got := signIn("users"); got != "one@example.com:second" {
		t.Errorf("after going back: %q", got)
	}
	signedIn("after going back")
}
