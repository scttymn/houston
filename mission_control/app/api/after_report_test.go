package api

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/scttymn/gantry/crypt"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare/cloudflaretest"
	"github.com/scttymn/houston/mission_control/test"
)

func TestAfterReportActivatesNotLiveDefaultWhenContextCancelled(t *testing.T) {
	keys, _ := crypt.ParseKeys(crypt.NewKey())
	crypt.Use(keys...)
	t.Cleanup(func() { crypt.Use() })

	d := test.DB(t)
	cf := cloudflaretest.New(t)
	cf.Zone("zbase", "svnmns.com", "active")
	if _, err := d.Write.Exec(`INSERT INTO installations (id, base_domain, dns_mode, cloudflare_zone_id, cloudflare_account_id, tunnel_id, cloudflare_api_token, cloudflare_connected_at)
		VALUES (1, 'svnmns.com', 'per_host', 'zbase', 'acct', 'tun', ?, CURRENT_TIMESTAMP)`, crypt.Of("cf-token")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Write.Exec(`INSERT INTO projects (id, name, app_service, services, domains, default_subdomain, domain_states, health, port, dns_initialized)
		VALUES (1, 'shop', 'web', '["web"]', '[]', 1, '{"shop.svnmns.com":{"state":"NOT LIVE","reason":"fallback after handover"}}', '/up', 3000, 1)`); err != nil {
		t.Fatal(err)
	}

	c := Controller{
		DB:         d,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Cloudflare: cf.URL,
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	c.afterReport(cancelled, models.Reported{Deploy: models.Deploy{ProjectID: 1, Status: "go"}})

	p, err := models.New(d.Read).ProjectByID(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := p.DomainStates.V["shop.svnmns.com"]; has {
		t.Errorf("NOT LIVE not cleared when request context was cancelled: %+v", p.DomainStates.V)
	}
	recs := cf.Records("zbase")
	if len(recs) != 1 || recs[0].Name != "shop.svnmns.com" {
		t.Errorf("zbase records = %+v, want shop.svnmns.com", recs)
	}
}
