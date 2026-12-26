package mission

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/scttymn/houston/internal/project"
)

func TestRequestFor(t *testing.T) {
	p, err := project.Parse(filepath.Join(t.TempDir(), "compose.yml"), []byte(`name: shop
services:
  web:
    build: .
    ports: ["80:80"]
    environment:
      DATABASE_URL: postgres://u:${DB_PASSWORD}@${DB_HOST:-db}/shop
      LEVEL: ${LEVEL:-info}
  db:
    image: postgres:17
x-houston:
  health: /up
  deploy: { on: tag, tags: "release-*" }
`))
	if err != nil {
		t.Fatal(err)
	}
	defaultSubdomain := true
	want := SyncRequest{
		Name: "shop", AppService: "web", Services: []string{"db", "web"}, DefaultSubdomain: &defaultSubdomain, Domains: []string{},
		Variables: []Variable{{Name: "DB_PASSWORD", Required: true}, {Name: "LEVEL", Required: false}},
		Health:    "/up", Port: 80,
		DeployRule: DeployRule{On: "tag", Branch: p.Houston.Deploy.Branch, Tags: "release-*"},
		Volumes:    []Volume{}, Databases: []Database{{Service: "db", Image: "postgres:17"}},
		Backups: &Backups{Schedule: "daily 03:00", KeepAuto: 14, KeepDeploy: 10},
		Details: &Details{Images: map[string]string{"db": "postgres:17"}},
	}
	if got := RequestFor(p); !reflect.DeepEqual(got, want) {
		t.Errorf("RequestFor =\n%#v\nwant\n%#v", got, want)
	}
}

func TestRequestForDefaultSubdomainFalse(t *testing.T) {
	p, err := project.Parse(filepath.Join(t.TempDir(), "compose.yml"), []byte(`name: shop
services:
  web:
    build: .
    ports: ["80:80"]
x-houston:
  health: /up
  default_subdomain: false
  domains: [shop.example.com, www.shop.example.com]
`))
	if err != nil {
		t.Fatal(err)
	}
	req := RequestFor(p)
	if req.HasDefaultSubdomain() {
		t.Error("HasDefaultSubdomain() = true, want false")
	}
	if got := req.Hostnames("svnmns.com"); !reflect.DeepEqual(got, []string{"shop.example.com", "www.shop.example.com"}) {
		t.Errorf("Hostnames = %v", got)
	}
	b, _ := json.Marshal(req)
	if !strings.Contains(string(b), `"default_subdomain":false`) {
		t.Errorf("JSON missing default_subdomain:false: %s", b)
	}

	legacy := SyncRequest{Name: "shop", Domains: []string{"shop.svnmns.com", "shop.example.com"}}
	if !legacy.HasDefaultSubdomain() {
		t.Error("legacy HasDefaultSubdomain() = false, want true")
	}
	if got := legacy.Hostnames("svnmns.com"); !reflect.DeepEqual(got, []string{"shop.svnmns.com", "shop.example.com"}) {
		t.Errorf("legacy Hostnames = %v", got)
	}
	if got := legacy.Hostnames(""); !reflect.DeepEqual(got, []string{"shop.svnmns.com", "shop.example.com"}) {
		t.Errorf("legacy Hostnames empty base = %v", got)
	}
}

// The data a backup holds: the app's named volumes, and the services whose
// image repository ends in postgres (spec §9).
func TestRequestForData(t *testing.T) {
	p, err := project.Parse(filepath.Join(t.TempDir(), "compose.yml"), []byte(`name: shop
services:
  app:
    build: .
    ports: ["80:80"]
    volumes: [".:/app", "media:/media", "storage:/rails/storage:ro"]
  pg: { image: "postgres:17" }
  pg2: { image: "docker.io/library/postgres:17-alpine" }
  pg3: { image: "ghcr.io/x/my-postgres@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" }
  cache: { image: "redis:7" }
  ts: { image: "timescale/timescaledb:latest-pg17" }
  pgadmin: { image: "dpage/pgadmin4" }
  notpg: { image: "postgres-exporter:1" }
  local: { image: "localhost:5000/postgres" }
volumes: { media: {}, storage: {} }
x-houston:
  health: /up
  backups: { schedule: "daily 22:15", keep: { auto: 3, deploy: 5 } }
`))
	if err != nil {
		t.Fatal(err)
	}
	got := RequestFor(p)
	if want := []Volume{{Name: "media", Path: "/media"}, {Name: "storage", Path: "/rails/storage"}}; !reflect.DeepEqual(got.Volumes, want) {
		t.Errorf("Volumes = %#v, want %#v", got.Volumes, want)
	}
	want := []Database{
		{Service: "local", Image: "localhost:5000/postgres"},
		{Service: "pg", Image: "postgres:17"},
		{Service: "pg2", Image: "docker.io/library/postgres:17-alpine"},
		{Service: "pg3", Image: "ghcr.io/x/my-postgres@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
	}
	if !reflect.DeepEqual(got.Databases, want) {
		t.Errorf("Databases = %#v, want %#v", got.Databases, want)
	}
	if got.MaintenancePage != "" {
		t.Errorf("MaintenancePage = %q without the key", got.MaintenancePage)
	}
	if data, _ := json.Marshal(got); strings.Contains(string(data), "maintenance_page") {
		t.Errorf("maintenance_page is sent without a page: %s", data)
	}
	p.Houston.MaintenancePage = "<h1>{{project}}</h1>"
	if RequestFor(p).MaintenancePage != "<h1>{{project}}</h1>" {
		t.Error("the page isn't sent")
	}
	if want := (&Backups{Schedule: "daily 22:15", KeepAuto: 3, KeepDeploy: 5}); !reflect.DeepEqual(got.Backups, want) {
		t.Errorf("Backups = %#v, want %#v", got.Backups, want)
	}
}

// What the project page shows beyond what Houston acts on: each service's
// image, the app's limits, and the console command the server runs.
func TestRequestForDetails(t *testing.T) {
	p, err := project.Parse(filepath.Join(t.TempDir(), "compose.yml"), []byte(`name: shop
services:
  web:
    build: .
    ports: ["80:80"]
    deploy: { resources: { limits: { cpus: "1.5", memory: 2g } } }
  db: { image: "postgres:17" }
  cache: { image: "redis:7" }
x-houston:
  health: /up
  commands:
    console: { dev: bin/rails console, server: bin/rails console -e production }
`))
	if err != nil {
		t.Fatal(err)
	}
	want := &Details{Images: map[string]string{"db": "postgres:17", "cache": "redis:7"}, CPUs: "1.5", Memory: "2 GB", Console: "bin/rails console -e production"}
	got := RequestFor(p).Details
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Details = %#v\nwant %#v", got, want)
	}
	b, _ := json.Marshal(RequestFor(p))
	if !strings.Contains(string(b), `"details":{"images":{"cache":"redis:7","db":"postgres:17"},"cpus":"1.5","memory":"2 GB","console":"bin/rails console -e production"}`) {
		t.Errorf("JSON = %s", b)
	}
}
