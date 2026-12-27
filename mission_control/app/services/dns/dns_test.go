package dns_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/gantry/crypt"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare/cloudflaretest"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/test"
)

func cloudflareFor(t *testing.T, perHost bool) (*cloudflaretest.Fake, dns.DNS) {
	f := cloudflaretest.New(t)
	f.Zone("zbase", "svnmns.com", "active")
	mode := ""
	if perHost {
		mode = "per_host"
	}
	return f, dns.DNS{API: f.URL, Installation: models.Installation{BaseDomain: "svnmns.com", DnsMode: mode, CloudflareZoneID: "zbase",
		CloudflareAccountID: "acct", TunnelID: "tun", CloudflareApiToken: crypt.Of("cf-token")}}
}

var shop = models.Project{Name: "shop"}

func TestPointDomain(t *testing.T) {
	ctx := context.Background()
	f, d := cloudflareFor(t, false)
	f.Zone("zcom", "example.com", "active")
	f.Zone("zpend", "pending.dev", "pending")
	f.Record("zcom", cloudflare.Record{Name: "old.example.com", Comment: "managed-by:houston project:blog"})
	f.Record("zcom", cloudflare.Record{Name: "hand.example.com", Comment: "made by hand"})
	f.Record("zcom", cloudflare.Record{Type: "MX", Name: "example.com", Content: "smtp.google.com"})
	f.Record("zcom", cloudflare.Record{Type: "TXT", Name: "example.com", Content: "v=spf1 include:_spf.google.com ~all"})
	f.Zone("zold", "old.dev", "active")
	f.Record("zold", cloudflare.Record{Type: "MX", Name: "old.dev", Content: "smtp.google.com"})
	f.Record("zold", cloudflare.Record{Type: "A", Name: "old.dev", Content: "198.51.100.7"})

	for domain, want := range map[string]models.DomainState{
		"shop.svnmns.com":      {State: "WILDCARD"},
		"www.shop.example.com": {State: "DNS OK"},
		"shop.pending.dev":     {State: "DNS PENDING", Reason: "the zone's nameservers aren't switched to Cloudflare yet"},
		"shop.example.org":     {State: "ZONE NOT IN CLOUDFLARE YET", Reason: "Add example.org to Cloudflare (adding a zone is manual), then add the domain again or run houston cloudflare repair"},
		"shop.notsvnmns.com":   {State: "ZONE NOT IN CLOUDFLARE YET", Reason: "Add notsvnmns.com to Cloudflare (adding a zone is manual), then add the domain again or run houston cloudflare repair"},
		"old.example.com":      {State: "NO-GO", Reason: "old.example.com belongs to project blog; if blog is gone or no longer auto-managed, remove the record in Cloudflare"},
		"hand.example.com":     {State: "NO-GO", Reason: "hand.example.com has a record Houston didn't create for shop; remove it in Cloudflare to move the domain here"},
		"example.com":          {State: "DNS OK"},
		"old.dev":              {State: "NO-GO", Reason: "old.dev has a record Houston didn't create for shop; remove it in Cloudflare to move the domain here"},
	} {
		if got := d.PointDomain(ctx, shop, domain); got != want {
			t.Errorf("%s: %+v, want %+v", domain, got, want)
		}
	}
	var made []string
	for _, r := range f.Records("zcom") {
		if r.Comment == "managed-by:houston project:shop" {
			made = append(made, r.Name)
		}
	}
	slices.Sort(made)
	if strings.Join(made, " ") != "example.com www.shop.example.com" {
		t.Errorf("made %v", made)
	}
	if got := f.Records("zcom"); got[2].Type != "MX" || got[3].Type != "TXT" {
		t.Errorf("the apex's mail records changed: %+v", got)
	}
	if got := f.Records("zold"); len(got) != 2 || got[1].Content != "198.51.100.7" {
		t.Errorf("the old host's address changed: %+v", got)
	}
	for _, call := range f.Calls() {
		if strings.HasSuffix(call, "zones?name=com") || strings.HasSuffix(call, "zones?name=org") {
			t.Errorf("asked for a TLD's zone: %s", call)
		}
	}

	f2, d2 := cloudflareFor(t, true)
	if got := d2.PointDomain(ctx, shop, "api.svnmns.com"); got.State != "DNS OK" || len(f2.Records("zbase")) != 1 {
		t.Errorf("under the base, host by host: %+v %+v", got, f2.Records("zbase"))
	}

	f.Fail("Rate limited")
	if got := d.PointDomain(ctx, shop, "www.shop.example.com"); got != (models.DomainState{State: "CAN'T CHECK", Reason: "Cloudflare: Rate limited"}) {
		t.Errorf("Cloudflare failing: %+v", got)
	}

	if b, _ := json.Marshal(models.DomainState{State: "DNS OK"}); string(b) != `{"state":"DNS OK","reason":null}` {
		t.Errorf("json %s", b)
	}
}

func TestRemoveDomain(t *testing.T) {
	ctx := context.Background()
	f, d := cloudflareFor(t, false)
	f.Zone("zcom", "example.com", "active")
	f.Record("zcom", cloudflare.Record{Name: "shop.example.com", Comment: "managed-by:houston project:shop", Content: "tun.cfargotunnel.com"})
	f.Record("zcom", cloudflare.Record{Name: "blog.example.com", Comment: "managed-by:houston project:blog", Content: "tun.cfargotunnel.com"})
	f.Record("zcom", cloudflare.Record{Name: "www.example.com", Comment: "managed-by:houston project:shop", Content: "other.cfargotunnel.com"})
	f.Record("zbase", cloudflare.Record{Name: "api.svnmns.com", Comment: "managed-by:houston project:shop", Content: "tun.cfargotunnel.com"})
	for _, domain := range []string{"shop.example.com", "blog.example.com", "api.svnmns.com", "shop.example.org", "www.example.com"} {
		res, err := d.RemoveDomain(ctx, shop, domain)
		if err != nil {
			t.Errorf("%s: %v", domain, err)
		}
		wantPrev := domain == "shop.example.com" || domain == "api.svnmns.com"
		if (res.Previous != nil) != wantPrev {
			t.Errorf("%s: Previous = %+v, want present=%v", domain, res.Previous, wantPrev)
		}
	}
	if got := f.Records("zcom"); len(got) != 2 || got[0].Name != "blog.example.com" || got[1].Name != "www.example.com" || len(f.Records("zbase")) != 0 {
		t.Errorf("left %+v %+v", got, f.Records("zbase"))
	}
}

func TestRoutes(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	for _, p := range []struct {
		name, domains string
		maintenance   bool
	}{{"shop", `["shop.example.com","shop.svnmns.com"]`, true}, {"blog", `[]`, false}, {"api", `["api.example.com","shop.example.com"]`, true}} {
		var since any
		if p.maintenance {
			since = time.Now()
		}
		if _, err := d.Write.Exec(`INSERT INTO projects (name, app_service, services, domains, health, port, maintenance_since) VALUES (?, 'web', '["web"]', ?, '/', 80, ?)`,
			p.name, p.domains, since); err != nil {
			t.Fatal(err)
		}
	}
	to := dns.Services{MissionControl: "http://mission-control:8080", Apps: "http://kamal-proxy:80"}
	rules, err := dns.Rules(ctx, models.New(d.Read), "svnmns.com", to)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(rules)
	want := `[{"hostname":"admin.svnmns.com","service":"http://mission-control:8080"},` +
		`{"hostname":"hooks.svnmns.com","path":"^/[a-z0-9-]+$","service":"http://mission-control:8080"},` +
		`{"hostname":"hooks.svnmns.com","service":"http_status:404"},` +
		`{"hostname":"api.svnmns.com","service":"http://mission-control:8080"},{"hostname":"api.example.com","service":"http://mission-control:8080"},` +
		`{"hostname":"shop.example.com","service":"http://mission-control:8080"},{"hostname":"shop.svnmns.com","service":"http://mission-control:8080"},` +
		`{"service":"http://kamal-proxy:80"}]`
	if string(b) != want {
		t.Errorf("rules\n %s\nwant\n %s", b, want)
	}

	f, cf := cloudflareFor(t, false)
	if err := cf.PushRoutes(ctx, models.New(d.Read), to); err != nil {
		t.Fatal(err)
	}
	if got := f.Tunnel("acct", "tun"); got != `{"config":{"ingress":`+want+`}}` {
		t.Errorf("pushed %s", got)
	}
}

func TestEnsureDomainAndConfigured(t *testing.T) {
	var _ dns.Provider = dns.DNS{}
	ctx := context.Background()
	f, d := cloudflareFor(t, false)
	if d.Configured() {
		t.Error("Configured() = true without CloudflareConnectedAt")
	}
	d.Installation.CloudflareConnectedAt.Time = time.Now()
	d.Installation.CloudflareConnectedAt.Valid = true
	if !d.Configured() {
		t.Error("Configured() = false with connected timestamp and token")
	}
	noToken := d
	noToken.Installation.CloudflareApiToken = crypt.Of("")
	if noToken.Configured() {
		t.Error("Configured() = true with empty token")
	}
	noTunnel := d
	noTunnel.Installation.TunnelID = ""
	if noTunnel.Configured() {
		t.Error("Configured() = true with empty tunnel_id")
	}

	f.Zone("zcom", "example.com", "active")
	f.Zone("zpend", "pending.dev", "pending")
	f.Record("zcom", cloudflare.Record{Name: "existing.example.com", Comment: "managed-by:houston project:shop", Content: "old.cfargotunnel.com"})
	f.Record("zcom", cloudflare.Record{Name: "foreign.example.com", Comment: "hand-made", Content: "1.2.3.4"})

	wc := d.EnsureDomain(ctx, shop, "shop.svnmns.com")
	if wc.State.State != "WILDCARD" || wc.Action != dns.PointUnchanged || wc.NeedsRollback() {
		t.Errorf("wildcard = %+v", wc)
	}
	fresh := d.EnsureDomain(ctx, shop, "new.example.com")
	if fresh.State.State != "DNS OK" || fresh.Action != dns.PointCreated || !fresh.NeedsRollback() {
		t.Errorf("fresh = %+v", fresh)
	}
	updated := d.EnsureDomain(ctx, shop, "existing.example.com")
	if updated.State.State != "DNS OK" || updated.Action != dns.PointRepointed || updated.Previous == nil || !updated.NeedsRollback() {
		t.Errorf("existing = %+v", updated)
	}
	pending := d.EnsureDomain(ctx, shop, "new.pending.dev")
	if pending.State.State != "DNS PENDING" || pending.Action != dns.PointCreated || !pending.NeedsRollback() {
		t.Errorf("pending = %+v", pending)
	}
	foreign := d.EnsureDomain(ctx, shop, "foreign.example.com")
	if foreign.State.State != "NO-GO" || foreign.Action != dns.PointUnchanged || foreign.NeedsRollback() {
		t.Errorf("foreign = %+v", foreign)
	}
	missingZone := d.EnsureDomain(ctx, shop, "shop.missing.org")
	if missingZone.State.State != "ZONE NOT IN CLOUDFLARE YET" || missingZone.Action != dns.PointUnchanged || missingZone.NeedsRollback() {
		t.Errorf("missingZone = %+v", missingZone)
	}
}

func TestRoutesOmitsDisabledDefaultSubdomain(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := d.Write.Exec(`INSERT INTO projects (name, app_service, services, domains, default_subdomain, health, port, maintenance_since)
		VALUES ('shop', 'web', '["web"]', '["shop.example.com"]', 0, '/', 80, ?)`, time.Now()); err != nil {
		t.Fatal(err)
	}
	to := dns.Services{MissionControl: "http://mission-control:8080", Apps: "http://kamal-proxy:80"}
	rules, err := dns.Rules(ctx, models.New(d.Read), "svnmns.com", to)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(rules)
	if strings.Contains(string(b), "shop.svnmns.com") {
		t.Errorf("default subdomain still routed: %s", b)
	}
	if !strings.Contains(string(b), `"hostname":"shop.example.com"`) {
		t.Errorf("custom domain missing: %s", b)
	}
}

func TestEnsureDomainReturnsPreviousAndRestoreDomainRestoresIt(t *testing.T) {
	ctx := context.Background()
	f, d := cloudflareFor(t, false)
	d.Installation.CloudflareConnectedAt.Time = time.Now()
	d.Installation.CloudflareConnectedAt.Valid = true
	f.Zone("zcom", "example.com", "active")
	f.Record("zcom", cloudflare.Record{
		Type:    "CNAME",
		Name:    "repoint.example.com",
		Content: "old.cfargotunnel.com",
		Proxied: false,
		Comment: "managed-by:houston project:shop",
	})

	res := d.EnsureDomain(ctx, shop, "repoint.example.com")
	if res.State.State != "DNS OK" || res.Action != dns.PointRepointed || res.Previous == nil || !res.NeedsRollback() {
		t.Fatalf("repoint EnsureDomain = %+v, want PointRepointed with Previous", res)
	}
	if res.Previous.Content != "old.cfargotunnel.com" || res.Previous.Proxied {
		t.Fatalf("Previous = %+v", res.Previous)
	}
	if got := f.Records("zcom")[0]; got.Content != "tun.cfargotunnel.com" || !got.Proxied {
		t.Fatalf("after EnsureDomain record = %+v", got)
	}

	if err := res.Rollback(ctx, d, shop, "repoint.example.com"); err != nil {
		t.Fatal(err)
	}
	if got := f.Records("zcom")[0]; got.Content != "old.cfargotunnel.com" || got.Proxied || got.Comment != "managed-by:houston project:shop" {
		t.Errorf("after Rollback record = %+v, want old record restored", got)
	}

	fresh := d.EnsureDomain(ctx, shop, "brandnew.example.com")
	if fresh.Action != dns.PointCreated || fresh.Previous != nil || !fresh.NeedsRollback() {
		t.Fatalf("fresh = %+v", fresh)
	}
	if err := fresh.Rollback(ctx, d, shop, "brandnew.example.com"); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.Records("zcom") {
		if r.Name == "brandnew.example.com" {
			t.Errorf("Rollback left brandnew.example.com behind: %+v", r)
		}
	}

	f.FailCall("POST /zones/zcom/dns_records", "timed out")
	failed := d.EnsureDomain(ctx, shop, "timeout.example.com")
	if failed.State.State != "CAN'T CHECK" || failed.Action != dns.PointUncertainCreate || failed.Previous != nil || !failed.NeedsRollback() {
		t.Errorf("failed Point = %+v, want PointUncertainCreate Previous=nil", failed)
	}
}

func TestEnsureDomainSkipsPatchWhenRecordAlreadyMatches(t *testing.T) {
	ctx := context.Background()
	f, d := cloudflareFor(t, false)
	d.Installation.CloudflareConnectedAt.Time = time.Now()
	d.Installation.CloudflareConnectedAt.Valid = true
	f.Zone("zcom", "example.com", "active")
	f.Record("zcom", cloudflare.Record{
		Type:    "CNAME",
		Name:    "same.example.com",
		Content: "tun.cfargotunnel.com",
		Proxied: true,
		Comment: "managed-by:houston project:shop",
	})

	res := d.EnsureDomain(ctx, shop, "same.example.com")
	if res.State.State != "DNS OK" || res.Action != dns.PointUnchanged || res.Previous == nil || res.NeedsRollback() {
		t.Fatalf("unchanged EnsureDomain = %+v, want PointUnchanged with Previous and NeedsRollback=false", res)
	}
	for _, call := range f.Calls() {
		if strings.HasPrefix(call, "PATCH ") || strings.HasPrefix(call, "POST ") {
			t.Errorf("EnsureDomain mutated an already-matching record: %s", call)
		}
	}
	if err := res.Rollback(ctx, d, shop, "same.example.com"); err != nil {
		t.Fatalf("Rollback on unchanged record: %v", err)
	}
	if len(f.Records("zcom")) != 1 {
		t.Errorf("Rollback deleted unchanged record: %+v", f.Records("zcom"))
	}
}

func TestTransferDomainOutcomesAndRollback(t *testing.T) {
	ctx := context.Background()
	f, d := cloudflareFor(t, false)
	f.Zone("zcom", "example.com", "active")
	f.Record("zcom", cloudflare.Record{Name: "move.example.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:shop"})
	f.Record("zcom", cloudflare.Record{Name: "foreign.example.com", Comment: "made by hand"})
	f.Record("zcom", cloudflare.Record{Name: "uncertain.example.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:shop"})
	f.Record("zcom", cloudflare.Record{Name: "owned.example.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:store"})
	f.Record("zcom", cloudflare.Record{Name: "drifted-move.example.com", Type: "CNAME", Content: "other.example.net", Proxied: true, Comment: "managed-by:houston project:shop"})
	f.Record("zcom", cloudflare.Record{Name: "drifted-owned.example.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: false, Comment: "managed-by:houston project:store"})

	missing, err := d.TransferDomain(ctx, "shop", "store", "absent.example.com")
	if err != nil || missing.Action != dns.TransferMissing || missing.NeedsRollback() {
		t.Fatalf("missing = %+v, %v", missing, err)
	}

	noZone, err := d.TransferDomain(ctx, "shop", "store", "absent.nozone.org")
	if err != nil || noZone.Action != dns.TransferNoZone || noZone.NeedsRollback() {
		t.Fatalf("noZone = %+v, %v", noZone, err)
	}

	foreign, err := d.TransferDomain(ctx, "shop", "store", "foreign.example.com")
	if err != nil || foreign.Action != dns.TransferUnchanged || foreign.NeedsRollback() {
		t.Fatalf("foreign = %+v, %v", foreign, err)
	}

	callsBeforeOwned := len(f.Calls())
	owned, err := d.TransferDomain(ctx, "shop", "store", "owned.example.com")
	if err != nil || owned.Action != dns.TransferAlreadyOwned || owned.Drifted || owned.NeedsRollback() {
		t.Fatalf("owned = %+v, %v", owned, err)
	}
	for _, call := range f.Calls()[callsBeforeOwned:] {
		if strings.HasPrefix(call, "PATCH ") {
			t.Errorf("TransferDomain patched an already-owned record: %s", call)
		}
	}

	driftedOwned, err := d.TransferDomain(ctx, "shop", "store", "drifted-owned.example.com")
	if err != nil || driftedOwned.Action != dns.TransferAlreadyOwned || !driftedOwned.Drifted || driftedOwned.NeedsRollback() {
		t.Fatalf("driftedOwned = %+v, %v", driftedOwned, err)
	}

	moved, err := d.TransferDomain(ctx, "shop", "store", "move.example.com")
	if err != nil || moved.Action != dns.TransferMoved || moved.Drifted || !moved.NeedsRollback() {
		t.Fatalf("moved = %+v, %v", moved, err)
	}
	if err := moved.Rollback(ctx, d, "shop", "store", "move.example.com"); err != nil {
		t.Fatalf("moved Rollback = %v", err)
	}
	if got := f.Records("zcom")[0].Comment; got != "managed-by:houston project:shop" {
		t.Errorf("after Rollback move.example.com comment = %q", got)
	}

	driftedMoved, err := d.TransferDomain(ctx, "shop", "store", "drifted-move.example.com")
	if err != nil || driftedMoved.Action != dns.TransferMoved || !driftedMoved.Drifted || !driftedMoved.NeedsRollback() {
		t.Fatalf("driftedMoved = %+v, %v", driftedMoved, err)
	}

	f.FailCall("PATCH /zones/zcom/dns_records/rec3", "gateway timeout")
	uncertain, err := d.TransferDomain(ctx, "shop", "store", "uncertain.example.com")
	if err == nil || uncertain.Action != dns.TransferUncertain || !uncertain.NeedsRollback() {
		t.Fatalf("uncertain = %+v, %v", uncertain, err)
	}
	if err := uncertain.Rollback(ctx, d, "shop", "store", "uncertain.example.com"); err != nil {
		t.Fatalf("uncertain Rollback on unmutated record should be a no-op, got %v", err)
	}

	f.FailCall("GET /zones/zcom/dns_records", "read failure")
	readFail, err := d.TransferDomain(ctx, "shop", "store", "move.example.com")
	if err == nil || readFail.Action != dns.TransferUnchanged || readFail.NeedsRollback() {
		t.Fatalf("readFail = %+v, %v", readFail, err)
	}
}

func TestRemoveProjectRecordsKeepsOtherProjectsHosts(t *testing.T) {
	ctx := context.Background()
	db := test.DB(t)
	for _, q := range []string{
		`INSERT INTO projects (id, name, app_service, services, domains, default_subdomain, health, port) VALUES
			(1, 'shop', 'web', '["web"]', '["store.svnmns.com","shared.example.com"]', 1, '/', 80),
			(2, 'store', 'web', '["web"]', '["shared.example.com","only-store.example.com"]', 1, '/', 80)`,
	} {
		if _, err := db.Write.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	store, err := models.New(db.Read).ProjectByID(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}

	f, d := cloudflareFor(t, true)
	f.Zone("zcom", "example.com", "active")
	f.Record("zbase", cloudflare.Record{Name: "store.svnmns.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:store"})
	f.Record("zcom", cloudflare.Record{Name: "shared.example.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:store"})
	f.Record("zcom", cloudflare.Record{Name: "only-store.example.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:store"})
	f.Record("zcom", cloudflare.Record{Name: "other-tunnel.example.com", Type: "CNAME", Content: "other.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:store"})

	events, err := d.RemoveProjectRecords(ctx, models.New(db.Read), store)
	if err != nil {
		t.Fatalf("RemoveProjectRecords: %v", err)
	}
	byName := map[string]cloudflare.Record{}
	for _, z := range []string{"zbase", "zcom"} {
		for _, r := range f.Records(z) {
			byName[r.Name] = r
		}
	}
	if rec, ok := byName["store.svnmns.com"]; !ok || rec.Comment != "managed-by:houston project:shop" {
		t.Errorf("store.svnmns.com = %+v (ok=%v), want kept and re-commented to shop", rec, ok)
	}
	if rec, ok := byName["shared.example.com"]; !ok || rec.Comment != "managed-by:houston project:shop" {
		t.Errorf("shared.example.com = %+v (ok=%v), want kept and re-commented to shop", rec, ok)
	}
	if _, ok := byName["only-store.example.com"]; ok {
		t.Errorf("only-store.example.com was not deleted: %+v", byName)
	}
	if rec, ok := byName["other-tunnel.example.com"]; !ok || rec.Comment != "managed-by:houston project:store" {
		t.Errorf("other-tunnel.example.com = %+v (ok=%v), want kept untouched", rec, ok)
	}
	if len(events) != 4 {
		t.Errorf("events = %+v, want 4", events)
	}

	f2, d2 := cloudflareFor(t, true)
	f2.Zone("zcom", "example.com", "active")
	f2.Record("zcom", cloudflare.Record{Name: "shared.example.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:store"})
	f2.FailCall("PATCH /zones/zcom/dns_records/rec1", "temporary patch error")
	events2, err := d2.RemoveProjectRecords(ctx, models.New(db.Read), store)
	if err != nil {
		t.Fatalf("RemoveProjectRecords with comment patch failure: %v", err)
	}
	if len(f2.Records("zcom")) != 1 || f2.Records("zcom")[0].Name != "shared.example.com" {
		t.Errorf("record deleted despite being owned elsewhere when PATCH failed: %+v", f2.Records("zcom"))
	}
	if len(events2) != 1 || events2[0].Removed || !strings.Contains(events2[0].Reason, "shop") || !strings.Contains(events2[0].Reason, "couldn't update comment") {
		t.Errorf("events2 = %+v", events2)
	}
}
