package models_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/test"
)

func TestValidDomain(t *testing.T) {
	maxDomain := strings.Repeat("x", 63) + "." + strings.Repeat("x", 63) + "." + strings.Repeat("x", 63) + "." + strings.Repeat("x", 61)
	tooLong := strings.Repeat("x", 63) + "." + strings.Repeat("x", 63) + "." + strings.Repeat("x", 63) + "." + strings.Repeat("x", 62)

	for _, d := range []string{
		"example.com",
		"a.io",
		"shop.example.com",
		"www.my-app-1.co.uk",
		"123.456.example",
		maxDomain,
	} {
		if !models.ValidDomain(d) {
			t.Errorf("ValidDomain(%q) = false, want true", d)
		}
	}

	for _, d := range []string{
		"",
		"localhost",
		"Example.com",
		"shop.example.com.",
		".example.com",
		"a..b.com",
		"-a.com",
		"a-.com",
		"*.example.com",
		"https://example.com",
		"example.com:443",
		"example.com/path",
		"bad_label.example.com",
		strings.Repeat("a", 64) + ".com",
		tooLong,
	} {
		if models.ValidDomain(d) {
			t.Errorf("ValidDomain(%q) = true, want false", d)
		}
	}
}

func TestNormalizeDomain(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
		ok   bool
	}{
		{"example.com", "example.com", true},
		{"  Shop.Example.COM \t\n", "shop.example.com", true},
		{"  LOCALHOST ", "localhost", false},
		{"", "", false},
		{"  https://Example.COM/path ", "https://example.com/path", false},
	} {
		got, ok := models.NormalizeDomain(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeDomain(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCustomDomains(t *testing.T) {
	for _, tc := range []struct {
		name    string
		project models.Project
		base    string
		want    []string
	}{
		{
			name:    "excludes default host and deduplicates",
			project: models.Project{Name: "shop", Domains: models.Names{V: []string{"shop.svnmns.com", "shop.example.com", "www.shop.example.com", "shop.example.com", "shop.svnmns.com"}}},
			base:    "svnmns.com",
			want:    []string{"shop.example.com", "www.shop.example.com"},
		},
		{
			name:    "keeps non-default subdomain under base",
			project: models.Project{Name: "shop", Domains: models.Names{V: []string{"api.svnmns.com", "shop.svnmns.com"}}},
			base:    "svnmns.com",
			want:    []string{"api.svnmns.com"},
		},
		{
			name:    "empty base does not filter default host",
			project: models.Project{Name: "shop", Domains: models.Names{V: []string{"shop.example.com", "shop.example.com"}}},
			base:    "",
			want:    []string{"shop.example.com"},
		},
		{
			name:    "no custom domains",
			project: models.Project{Name: "shop", Domains: models.Names{V: []string{"shop.svnmns.com"}}},
			base:    "svnmns.com",
			want:    []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.project.CustomDomains(tc.base)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("CustomDomains(%q) = %#v, want %#v", tc.base, got, tc.want)
			}
		})
	}
}

func TestHostnamesAndPrimaryHost(t *testing.T) {
	for _, tc := range []struct {
		name        string
		project     models.Project
		base        string
		wantHosts   []string
		wantPrimary string
	}{
		{
			name:        "default subdomain on with custom domains",
			project:     models.Project{Name: "shop", DefaultSubdomain: true, Domains: models.Names{V: []string{"shop.example.com", "shop.svnmns.com", "shop.example.com", "www.shop.example.com"}}},
			base:        "svnmns.com",
			wantHosts:   []string{"shop.svnmns.com", "shop.example.com", "www.shop.example.com"},
			wantPrimary: "shop.svnmns.com",
		},
		{
			name:        "default subdomain off filters legacy default host from Domains",
			project:     models.Project{Name: "shop", DefaultSubdomain: false, Domains: models.Names{V: []string{"shop.svnmns.com", "shop.example.com", "shop.example.com", "www.shop.example.com"}}},
			base:        "svnmns.com",
			wantHosts:   []string{"shop.example.com", "www.shop.example.com"},
			wantPrimary: "shop.example.com",
		},
		{
			name:        "default subdomain off and no custom domains",
			project:     models.Project{Name: "shop", DefaultSubdomain: false, Domains: models.Names{V: []string{"shop.svnmns.com"}}},
			base:        "svnmns.com",
			wantHosts:   []string{},
			wantPrimary: "",
		},
		{
			name:        "default subdomain on with empty base omits default host",
			project:     models.Project{Name: "shop", DefaultSubdomain: true, Domains: models.Names{V: []string{"shop.example.com"}}},
			base:        "",
			wantHosts:   []string{"shop.example.com"},
			wantPrimary: "shop.example.com",
		},
		{
			name:        "default subdomain on with empty base and no custom domains",
			project:     models.Project{Name: "shop", DefaultSubdomain: true},
			base:        "",
			wantHosts:   []string{},
			wantPrimary: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.project.Hostnames(tc.base); !reflect.DeepEqual(got, tc.wantHosts) {
				t.Errorf("Hostnames(%q) = %#v, want %#v", tc.base, got, tc.wantHosts)
			}
			if got := tc.project.PrimaryHost(tc.base); got != tc.wantPrimary {
				t.Errorf("PrimaryHost(%q) = %q, want %q", tc.base, got, tc.wantPrimary)
			}
		})
	}
}

func TestInitialDomainStates(t *testing.T) {
	auto := models.Project{
		Name:                 "shop",
		DefaultSubdomain:     true,
		CloudflareAutoConfig: true,
		Domains:              models.Names{V: []string{"shop.svnmns.com", "shop.example.com", "www.shop.example.com", "shop.example.com"}},
	}
	wantAuto := map[string]models.DomainState{
		"shop.example.com":     {State: "AFTER FIRST GO", Reason: "pointed here once a deploy of shop is GO"},
		"www.shop.example.com": {State: "AFTER FIRST GO", Reason: "pointed here once a deploy of shop is GO"},
	}
	if got := models.InitialDomainStates(auto, "svnmns.com"); !reflect.DeepEqual(got, wantAuto) {
		t.Errorf("auto-config on = %#v, want %#v", got, wantAuto)
	}

	manual := models.Project{
		Name:                 "shop",
		DefaultSubdomain:     false,
		CloudflareAutoConfig: false,
		Domains:              models.Names{V: []string{"shop.svnmns.com", "shop.example.com"}},
	}
	wantManual := map[string]models.DomainState{
		"shop.example.com": {State: "MANUAL", Reason: "Cloudflare auto-config is off; manage DNS yourself"},
	}
	if got := models.InitialDomainStates(manual, "svnmns.com"); !reflect.DeepEqual(got, wantManual) {
		t.Errorf("auto-config off = %#v, want %#v", got, wantManual)
	}

	empty := models.Project{Name: "shop", CloudflareAutoConfig: true}
	if got := models.InitialDomainStates(empty, "svnmns.com"); got == nil || len(got) != 0 {
		t.Errorf("empty = %#v, want empty non-nil map", got)
	}
}

func TestDomainSettingsQueries(t *testing.T) {
	ctx := context.Background()
	d := test.DB(t)
	q := models.New(d.Write)

	p := save(t, d, shop)
	if !p.DefaultSubdomain || !p.CloudflareAutoConfig {
		t.Fatalf("new project defaults: DefaultSubdomain=%v CloudflareAutoConfig=%v, want true, true", p.DefaultSubdomain, p.CloudflareAutoConfig)
	}

	now := time.Now().UTC().Truncate(time.Second)
	states := map[string]models.DomainState{
		"shop.example.com": {State: "MANUAL", Reason: "Cloudflare auto-config is off; manage DNS yourself"},
	}
	updated, err := q.SetDomains(ctx, models.SetDomainsParams{
		Domains:              models.Names{V: []string{"shop.example.com"}},
		DefaultSubdomain:     false,
		CloudflareAutoConfig: false,
		DomainStates:         models.DomainStates{V: states},
		UpdatedAt:            now,
		ID:                   p.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.DefaultSubdomain || updated.CloudflareAutoConfig || !reflect.DeepEqual(updated.Domains.V, []string{"shop.example.com"}) || !reflect.DeepEqual(updated.DomainStates.V, states) {
		t.Errorf("SetDomains returned %+v", updated)
	}
}

func TestInheritedDomains(t *testing.T) {
	for _, tc := range []struct {
		name        string
		from        models.Project
		toName      string
		base        string
		wantCustom  []string
		wantDefault bool
	}{
		{
			name:        "preserves custom domains and default subdomain flag",
			from:        models.Project{Name: "shop", DefaultSubdomain: true, Domains: models.Names{V: []string{"shop.svnmns.com", "shop.example.com"}}},
			toName:      "store",
			base:        "svnmns.com",
			wantCustom:  []string{"shop.example.com"},
			wantDefault: true,
		},
		{
			name:        "promotes target default subdomain when inherited from source custom domains",
			from:        models.Project{Name: "shop", DefaultSubdomain: false, Domains: models.Names{V: []string{"store.svnmns.com"}}},
			toName:      "store",
			base:        "svnmns.com",
			wantCustom:  []string{},
			wantDefault: true,
		},
		{
			name:        "promotes target default subdomain while keeping other custom domains",
			from:        models.Project{Name: "shop", DefaultSubdomain: false, Domains: models.Names{V: []string{"store.svnmns.com", "shop.example.com"}}},
			toName:      "store",
			base:        "svnmns.com",
			wantCustom:  []string{"shop.example.com"},
			wantDefault: true,
		},
		{
			name:        "keeps default subdomain off when target default host is absent",
			from:        models.Project{Name: "shop", DefaultSubdomain: false, Domains: models.Names{V: []string{"shop.svnmns.com", "custom.example.com"}}},
			toName:      "store",
			base:        "svnmns.com",
			wantCustom:  []string{"custom.example.com"},
			wantDefault: false,
		},
		{
			name:        "empty base preserves custom domains and flag",
			from:        models.Project{Name: "shop", DefaultSubdomain: false, Domains: models.Names{V: []string{"custom.example.com"}}},
			toName:      "store",
			base:        "",
			wantCustom:  []string{"custom.example.com"},
			wantDefault: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			custom, def := models.InheritedDomains(tc.from, tc.toName, tc.base)
			if !reflect.DeepEqual(custom, tc.wantCustom) || def != tc.wantDefault {
				t.Errorf("InheritedDomains = (%#v, %v), want (%#v, %v)", custom, def, tc.wantCustom, tc.wantDefault)
			}
		})
	}
}
