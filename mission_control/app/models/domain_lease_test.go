package models_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/internal/mission"
	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/test"
)

func TestDomainLeaseLifecycleAndExpiry(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	if _, err := d.Write.Exec(`INSERT INTO projects (id, name, app_service, services, health, port) VALUES (1, 'shop', 'web', '["web"]', '/up', 3000)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)

	var first models.DomainLease
	err := d.Tx(ctx, func(tx *db.Tx) error {
		var ok bool
		var err error
		first, ok, err = models.AcquireDomainLease(ctx, models.New(tx), 1, now)
		if err != nil {
			return err
		}
		if !ok || first.Token == "" {
			t.Fatalf("first acquire = %+v, %v", first, ok)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	err = d.Tx(ctx, func(tx *db.Tx) error {
		_, ok, err := models.AcquireDomainLease(ctx, models.New(tx), 1, now.Add(time.Minute))
		if err != nil {
			return err
		}
		if ok {
			t.Fatal("second acquire succeeded while first lease active")
		}
		p, err := models.New(tx).ProjectByID(ctx, 1)
		if err != nil {
			return err
		}
		refusedErr := models.RefuseIfDomainLeased(ctx, models.New(tx), p, now.Add(time.Minute))
		var refused models.Refused
		if !errors.As(refusedErr, &refused) || !strings.Contains(refused.Msg, "domains are being updated") {
			t.Fatalf("RefuseIfDomainLeased = %v, want Refused", refusedErr)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	wrong := models.DomainLease{ProjectID: 1, Token: "wrong-token"}
	if err := models.ReleaseDomainLease(d, wrong); err != nil {
		t.Fatal(err)
	}
	err = d.Tx(ctx, func(tx *db.Tx) error {
		_, ok, err := models.AcquireDomainLease(ctx, models.New(tx), 1, now.Add(time.Minute))
		if err != nil {
			return err
		}
		if ok {
			t.Fatal("wrong token released active lease")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	expiredNow := now.Add(models.DomainLeaseTTL + time.Second)
	var recovered models.DomainLease
	err = d.Tx(ctx, func(tx *db.Tx) error {
		var ok bool
		var err error
		recovered, ok, err = models.AcquireDomainLease(ctx, models.New(tx), 1, expiredNow)
		if err != nil {
			return err
		}
		if !ok || recovered.Token == "" || recovered.Token == first.Token {
			t.Fatalf("expired acquire = %+v, %v", recovered, ok)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := models.ReleaseDomainLease(d, recovered); err != nil {
		t.Fatal(err)
	}
	err = d.Tx(ctx, func(tx *db.Tx) error {
		p, err := models.New(tx).ProjectByID(ctx, 1)
		if err != nil {
			return err
		}
		if err := models.RefuseIfDomainLeased(ctx, models.New(tx), p, expiredNow.Add(time.Second)); err != nil {
			t.Fatalf("after release: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestClaimNextAndStartDeployRespectDomainLease(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	now := time.Now().UTC().Truncate(time.Second)
	for _, q := range []string{
		`INSERT INTO projects (id, name, app_service, services, health, port) VALUES
			(1, 'shop', 'web', '["web"]', '/up', 3000),
			(2, 'blog', 'web', '["web"]', '/up', 3000)`,
	} {
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Write.Exec(`INSERT INTO deploys (project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (1, 1, 'deploy', 'queued', ?, 'refs/heads/main', ?)`, strings.Repeat("a", 40), now); err != nil {
		t.Fatal(err)
	}

	var lease models.DomainLease
	if err := d.Tx(ctx, func(tx *db.Tx) error {
		var ok bool
		var err error
		lease, ok, err = models.AcquireDomainLease(ctx, models.New(tx), 1, now)
		if err != nil || !ok {
			t.Fatalf("acquire = %v, %v", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var claimed *models.Started
	if err := d.Tx(ctx, func(tx *db.Tx) (err error) {
		claimed, err = models.ClaimNext(ctx, tx, "houston-runner-1", now.Add(time.Second))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if claimed != nil && claimed.Deploy.ID != 0 {
		t.Fatalf("ClaimNext claimed leased project deploy: %+v", claimed)
	}

	if err := d.Tx(ctx, func(tx *db.Tx) error {
		p, err := models.New(tx).ProjectByID(ctx, 1)
		if err != nil {
			return err
		}
		_, err = models.StartDeploy(ctx, tx, p, strings.Repeat("b", 40), "refs/heads/main", now.Add(time.Second))
		var refused models.Refused
		if !errors.As(err, &refused) || !strings.Contains(refused.Msg, "domains are being updated") {
			t.Fatalf("StartDeploy while leased = %v, want Refused", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := models.ReleaseDomainLease(d, lease); err != nil {
		t.Fatal(err)
	}

	if err := d.Tx(ctx, func(tx *db.Tx) (err error) {
		claimed, err = models.ClaimNext(ctx, tx, "houston-runner-1", now.Add(2*time.Second))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.Deploy.ProjectID != 1 {
		t.Fatalf("ClaimNext after release = %+v, want project 1 deploy", claimed)
	}
}

func TestRequestCopyReReadsSourceAndRespectsDomainLease(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	now := time.Now().UTC().Truncate(time.Second)
	for _, q := range []string{
		`INSERT INTO installations (id, base_domain) VALUES (1, 'svnmns.com')`,
		`INSERT INTO projects (id, name, app_service, services, domains, default_subdomain, cloudflare_auto_config, health, port, repo_url, branch, compose_path)
			VALUES (1, 'shop', 'web', '["web"]', '["old.example.com"]', 1, 1, '/up', 3000, 'git@example:shop.git', 'main', 'compose.yml')`,
		`INSERT INTO deploys (project_id, number, kind, status, sha, ref, proposed_name, heartbeat_at)
			VALUES (1, 1, 'deploy', 'hold', '` + strings.Repeat("a", 40) + `', 'refs/heads/main', 'store', CURRENT_TIMESTAMP)`,
	} {
		if _, err := d.Write.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	from, err := models.New(d.Read).ProjectByID(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	inspection := &mission.Inspection{
		Sync: mission.SyncRequest{
			Name:       "store",
			AppService: "web",
			Services:   []string{"web"},
			Domains:    []string{},
			Variables:  []mission.Variable{},
			Health:     "/up",
			Port:       3000,
			DeployRule: mission.DeployRule{On: "commit", Branch: "main"},
		},
	}

	var lease models.DomainLease
	if err := d.Tx(ctx, func(tx *db.Tx) error {
		var ok bool
		var err error
		lease, ok, err = models.AcquireDomainLease(ctx, models.New(tx), 1, now)
		if err != nil || !ok {
			t.Fatalf("acquire = %v, %v", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err = models.RequestCopy(ctx, d, func(context.Context, models.Project) (string, *mission.Inspection, string) {
		t.Error("repo read ran while source held domain lease")
		return strings.Repeat("a", 40), inspection, ""
	}, from, "shop", "admin", now.Add(time.Second))
	var refused models.Refused
	if !errors.As(err, &refused) || !strings.Contains(refused.Msg, "domains are being updated") {
		t.Fatalf("RequestCopy while leased = %v, want Refused", err)
	}
	if err := models.ReleaseDomainLease(d, lease); err != nil {
		t.Fatal(err)
	}

	_, err = models.RequestCopy(ctx, d, func(context.Context, models.Project) (string, *mission.Inspection, string) {
		if _, err := d.Write.Exec(`UPDATE projects SET domains = '["fresh.example.com"]', default_subdomain = 0, cloudflare_auto_config = 0 WHERE id = 1`); err != nil {
			t.Fatal(err)
		}
		return strings.Repeat("a", 40), inspection, ""
	}, from, "shop", "admin", now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("RequestCopy failed: %v", err)
	}
	copied, err := models.New(d.Read).ProjectByName(ctx, "store")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(copied.Domains.V, []string{"fresh.example.com"}) || copied.DefaultSubdomain || copied.CloudflareAutoConfig {
		t.Errorf("copied inherited stale domains: domains=%v default=%v auto=%v", copied.Domains.V, copied.DefaultSubdomain, copied.CloudflareAutoConfig)
	}
}
