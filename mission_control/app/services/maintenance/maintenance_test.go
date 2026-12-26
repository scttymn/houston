package maintenance_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/scttymn/gantry/crypt"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/maintenance"
	"github.com/scttymn/houston/mission_control/test"
)

type fakeProvider struct {
	configured bool
	pushErr    error
	pushed     int
}

func (f *fakeProvider) Configured() bool            { return f.configured }
func (f *fakeProvider) Check(context.Context) error { return nil }
func (f *fakeProvider) PointDomain(context.Context, models.Project, string) models.DomainState {
	return models.DomainState{}
}
func (f *fakeProvider) EnsureDomain(context.Context, models.Project, string) dns.PointResult {
	return dns.PointResult{}
}
func (f *fakeProvider) RemoveDomain(context.Context, models.Project, string) (dns.RemoveResult, error) {
	return dns.RemoveResult{}, nil
}
func (f *fakeProvider) RestoreDomain(context.Context, models.Project, string, cloudflare.Record) error {
	return nil
}
func (f *fakeProvider) TransferDomain(context.Context, string, string, string) (dns.TransferResult, error) {
	return dns.TransferResult{}, nil
}
func (f *fakeProvider) RemoveProjectRecords(context.Context, *models.Queries, models.Project) ([]dns.RemovalEvent, error) {
	return nil, nil
}
func (f *fakeProvider) PointServiceHost(context.Context, string) models.DomainState {
	return models.DomainState{State: "DNS OK"}
}
func (f *fakeProvider) PushRoutes(context.Context, *models.Queries, dns.Services) error {
	f.pushed++
	return f.pushErr
}

func TestSwitchUsesCustomProvider(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := d.Write.Exec(`INSERT INTO installations (id, base_domain, tunnel_id, cloudflare_connected_at) VALUES (1, 'svnmns.com', 'tun', CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Write.Exec(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES (1, 'shop', 'web', '["web"]', '[]', '/up', 80)`); err != nil {
		t.Fatal(err)
	}
	p, err := models.New(d.Read).ProjectByID(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	prov := &fakeProvider{configured: true}
	sw := maintenance.Switch{
		DB:       d,
		Services: dns.Services{MissionControl: "http://mc:8080", Apps: "http://proxy:80"},
		Provider: func(models.Installation) dns.Provider { return prov },
	}
	now := time.Now().UTC().Truncate(time.Second)
	on, err := sw.On(ctx, p, "admin", "brb", now)
	if err != nil || !on.MaintenanceSince.Valid || prov.pushed != 1 {
		t.Fatalf("On = %+v, %v, pushed %d", on, err, prov.pushed)
	}

	prov.pushErr = &cloudflare.Error{Msg: "Tunnel not found", Status: 404}
	_, err = sw.Off(ctx, on, now.Add(time.Minute))
	var failed maintenance.Failed
	if !errors.As(err, &failed) || string(failed) != "Cloudflare said no: Tunnel not found" {
		t.Fatalf("Off fail = %v", err)
	}
	reloaded, _ := models.New(d.Read).ProjectByID(ctx, 1)
	if !reloaded.MaintenanceSince.Valid {
		t.Error("failed Off did not roll back maintenance_since")
	}

	prov.configured = false
	_, err = sw.Off(ctx, reloaded, now.Add(2*time.Minute))
	if !errors.As(err, &failed) || string(failed) != "Cloudflare isn't connected, so there's no tunnel to route through" {
		t.Fatalf("unconfigured = %v", err)
	}
}

func TestSwitchDefaultProviderRejectsMissingTokenOrTunnel(t *testing.T) {
	ctx := context.Background()
	keys, _ := crypt.ParseKeys(crypt.NewKey())
	crypt.Use(keys...)
	t.Cleanup(func() { crypt.Use() })

	d := test.DB(t)
	if _, err := d.Write.Exec(`INSERT INTO installations (id, base_domain, tunnel_id, cloudflare_connected_at) VALUES (1, 'svnmns.com', 'tun', CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Write.Exec(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES (1, 'shop', 'web', '["web"]', '[]', '/up', 80)`); err != nil {
		t.Fatal(err)
	}
	p, err := models.New(d.Read).ProjectByID(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	sw := maintenance.Switch{
		DB:         d,
		Services:   dns.Services{MissionControl: "http://mc:8080", Apps: "http://proxy:80"},
		Cloudflare: "http://127.0.0.1:1",
	}
	now := time.Now().UTC().Truncate(time.Second)

	_, err = sw.On(ctx, p, "admin", "brb", now)
	var failed maintenance.Failed
	if !errors.As(err, &failed) || string(failed) != "Cloudflare isn't connected, so there's no tunnel to route through" {
		t.Fatalf("missing token = %v", err)
	}

	if _, err := d.Write.Exec(`UPDATE installations SET cloudflare_api_token = ?, tunnel_id = '' WHERE id = 1`, crypt.Of("cf-token")); err != nil {
		t.Fatal(err)
	}
	_, err = sw.On(ctx, p, "admin", "brb", now)
	if !errors.As(err, &failed) || string(failed) != "Cloudflare isn't connected, so there's no tunnel to route through" {
		t.Fatalf("missing tunnel = %v", err)
	}
}
