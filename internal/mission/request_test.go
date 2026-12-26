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
	want := SyncRequest{
		Name: "shop", AppService: "web", Services: []string{"db", "web"}, Domains: []string{},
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

func TestRequestForDefaultSubdomain(t *testing.T) {
	omitted, err := project.Parse(filepath.Join(t.TempDir(), "compose.yml"), []byte(`name: shop
services:
  web: { build: ., ports: ["80:80"] }
x-houston:
  health: /up
`))
	if err != nil {
		t.Fatal(err)
	}
	reqOmitted := RequestFor(omitted)
	if reqOmitted.DefaultSubdomain != nil {
		t.Errorf("omitted DefaultSubdomain = %v, want nil", *reqOmitted.DefaultSubdomain)
	}
	if b, _ := json.Marshal(reqOmitted); strings.Contains(string(b), "default_subdomain") {
		t.Errorf("omitted default_subdomain serialized: %s", b)
	}

	disabled, err := project.Parse(filepath.Join(t.TempDir(), "compose.yml"), []byte(`name: shop
services:
  web: { build: ., ports: ["80:80"] }
x-houston:
  health: /up
  domains: [shop.example.com]
  default_subdomain: false
`))
	if err != nil {
		t.Fatal(err)
	}
	reqDisabled := RequestFor(disabled)
	if reqDisabled.DefaultSubdomain == nil || *reqDisabled.DefaultSubdomain {
		t.Fatalf("disabled DefaultSubdomain = %v, want false", reqDisabled.DefaultSubdomain)
	}
	if b, _ := json.Marshal(reqDisabled); !strings.Contains(string(b), `"default_subdomain":false`) {
		t.Errorf("false default_subdomain JSON = %s", b)
	}

	enabled, err := project.Parse(filepath.Join(t.TempDir(), "compose.yml"), []byte(`name: shop
services:
  web: { build: ., ports: ["80:80"] }
x-houston:
  health: /up
  default_subdomain: true
`))
	if err != nil {
		t.Fatal(err)
	}
	reqEnabled := RequestFor(enabled)
	if reqEnabled.DefaultSubdomain == nil || !*reqEnabled.DefaultSubdomain {
		t.Fatalf("enabled DefaultSubdomain = %v, want true", reqEnabled.DefaultSubdomain)
	}
	if b, _ := json.Marshal(reqEnabled); !strings.Contains(string(b), `"default_subdomain":true`) {
		t.Errorf("true default_subdomain JSON = %s", b)
	}
}
