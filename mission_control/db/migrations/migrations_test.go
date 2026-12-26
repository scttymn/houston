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
	if _, err := migrations.Rollback(ctx, d, 1); err != nil {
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
	if _, err := migrations.Rollback(ctx, d, 1); err != nil {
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
	if _, err := migrations.Rollback(ctx, d, 1); err != nil {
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
	if _, err := migrations.Rollback(ctx, d, 1); err != nil {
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
	if _, err := migrations.Rollback(ctx, d, 1); err != nil {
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
