package mission

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const token = "runner-token-for-tests-0123456789abcdef"

func server(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body map[string]any)) *Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"the runner token is missing or wrong"}`)
			return
		}
		var body map[string]any
		if data, _ := io.ReadAll(r.Body); len(data) > 0 {
			if err := json.Unmarshal(data, &body); err != nil {
				t.Errorf("%s %s: body isn't JSON: %s", r.Method, r.URL.Path, data)
			}
		}
		handle(w, r, body)
	}))
	t.Cleanup(s.Close)
	return New(s.URL, token)
}

func TestClientTalksToMissionControl(t *testing.T) {
	ctx := context.Background()
	var seen []string
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "POST /api/projects/sync":
			want := map[string]any{
				"name": "equip", "app_service": "app", "services": []any{"app", "db"}, "domains": []any{},
				"variables": []any{map[string]any{"name": "RAILS_MASTER_KEY", "required": true}},
				"health":    "/up", "port": float64(80), "deploy_rule": map[string]any{"on": "commit", "branch": "main", "tags": "v*"},
			}
			if !reflect.DeepEqual(body, want) {
				t.Errorf("sync body = %#v\nwant %#v", body, want)
			}
			io.WriteString(w, `{"project":"equip","host":"equip.svnmns.com","dns":"per_host","generation":2}`)
		case "GET /api/projects/equip/secrets/RAILS_MASTER_KEY":
			io.WriteString(w, "k3y $HOME café")
		case "GET /api/projects/equip/secrets/SENTRY_DSN":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"no value for SENTRY_DSN"}`)
		case "POST /api/projects/equip/deploys":
			if body["sha"] != strings.Repeat("a", 40) || body["ref"] != "refs/heads/main" {
				t.Errorf("start body = %v", body)
			}
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":7,"number":3,"token":"deploy-token","took_over":2}`)
		case "PATCH /api/deploys/7":
			if r.Header.Get("X-Houston-Deploy-Token") != "deploy-token" {
				t.Errorf("report without the deploy token")
			}
			want := map[string]any{"step": "Build", "log": "line\n"}
			if !reflect.DeepEqual(body, want) {
				t.Errorf("report body = %#v, want %#v (empty fields omitted)", body, want)
			}
			io.WriteString(w, `{"number":3,"status":"in_flight"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})

	res, err := c.Sync(ctx, SyncRequest{Name: "equip", AppService: "app", Services: []string{"app", "db"}, Domains: []string{},
		Variables: []Variable{{Name: "RAILS_MASTER_KEY", Required: true}}, Health: "/up", Port: 80,
		DeployRule: DeployRule{On: "commit", Branch: "main", Tags: "v*"}})
	if err != nil || !reflect.DeepEqual(res, SyncResult{Generation: 2, Project: "equip", Host: "equip.svnmns.com", DNS: "per_host"}) {
		t.Errorf("Sync = %+v, %v", res, err)
	}
	if v, ok, err := c.Secret(ctx, "equip", "RAILS_MASTER_KEY"); v != "k3y $HOME café" || !ok || err != nil {
		t.Errorf("Secret = %q, %v, %v", v, ok, err)
	}
	if v, ok, err := c.Secret(ctx, "equip", "SENTRY_DSN"); v != "" || ok || err != nil {
		t.Errorf("unset Secret = %q, %v, %v", v, ok, err)
	}
	d, err := c.StartDeploy(ctx, "equip", strings.Repeat("a", 40), "refs/heads/main")
	if err != nil || d.ID != 7 || d.Number != 3 || d.Token != "deploy-token" || d.TookOver != 2 {
		t.Errorf("StartDeploy = %+v, %v", d, err)
	}
	if err := c.Report(ctx, d, Progress{Step: "Build", Log: "line\n"}); err != nil {
		t.Errorf("Report: %v", err)
	}
	if len(seen) != 5 {
		t.Errorf("requests = %v", seen)
	}
}

func TestClientErrors(t *testing.T) {
	ctx := context.Background()
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/projects/sync":
			w.WriteHeader(http.StatusUnprocessableEntity)
			io.WriteString(w, `{"error":"HOLD: set RAILS_MASTER_KEY and SECRET in Mission Control first","missing":["RAILS_MASTER_KEY","SECRET"]}`)
		case "POST /api/projects/equip/deploys":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"deploy #4 is in flight (last heard from 2026-09-23T07:00:00Z)","number":4}`)
		case "PATCH /api/deploys/7":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"deploy #3 is no longer in flight (abandoned); it was finished or taken over"}`)
		case "GET /api/projects/equip/secrets/BROKEN":
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	_, err := c.Sync(ctx, SyncRequest{Name: "equip"})
	var hold *HoldError
	if !errors.As(err, &hold) || !reflect.DeepEqual(hold.Missing, []string{"RAILS_MASTER_KEY", "SECRET"}) {
		t.Errorf("Sync HOLD: err = %v", err)
	}
	_, err = c.StartDeploy(ctx, "equip", strings.Repeat("a", 40), "refs/heads/main")
	var busy *BusyError
	if !errors.As(err, &busy) || busy.Number != 4 {
		t.Errorf("StartDeploy busy: err = %v", err)
	}
	if err := c.Report(ctx, Deploy{ID: 7, Token: "t"}, Progress{Status: "go"}); !errors.Is(err, ErrTakenOver) {
		t.Errorf("Report after takeover: err = %v, want ErrTakenOver", err)
	}
	if _, _, err := c.Secret(ctx, "equip", "BROKEN"); err == nil {
		t.Error("Secret on a 500: want an error")
	}
	if _, err := New(c.URL, "wrong").Sync(ctx, SyncRequest{Name: "equip"}); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("wrong token: err = %v, want ErrUnauthorized", err)
	}
}

func TestFromEnvironment(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }

	if _, err := FromEnvironment(getenv, home); err == nil || !strings.Contains(err.Error(), "HOUSTON_TOKEN") || !strings.Contains(err.Error(), ".config/houston/runner-token") {
		t.Errorf("no token: err = %v, want one naming HOUSTON_TOKEN and the file", err)
	}

	os.MkdirAll(filepath.Join(home, ".config", "houston"), 0o700)
	os.WriteFile(filepath.Join(home, ".config", "houston", "runner-token"), []byte("from-file\n"), 0o600)
	c, err := FromEnvironment(getenv, home)
	if err != nil || c.URL != "http://127.0.0.1:3000" || c.token != "from-file" {
		t.Errorf("from file: %+v, %v", c, err)
	}

	env["HOUSTON_TOKEN"] = "from-env"
	env["HOUSTON_URL"] = "http://mc.test:3000/"
	c, err = FromEnvironment(getenv, home)
	if err != nil || c.URL != "http://mc.test:3000" || c.token != "from-env" {
		t.Errorf("from env: %+v, %v", c, err)
	}
}

func TestClientClaims(t *testing.T) {
	ctx := context.Background()
	answer := http.StatusOK
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if r.Method+" "+r.URL.Path != "POST /api/runner/jobs/claim" || body["runner"] != "houston-runner-1" || body["wait"] != float64(25) {
			t.Errorf("claim request: %s %s %v", r.Method, r.URL.Path, body)
		}
		w.WriteHeader(answer)
		if answer == http.StatusOK {
			io.WriteString(w, `{"deploy":{"id":7,"number":3,"token":"tok","sha":"`+strings.Repeat("a", 40)+`","ref":"refs/heads/main","took_over":2},
				"project":{"name":"garage","repo_url":"git@forgejo:houston/garage.git","branch":"main","compose_path":"compose.yml","deploy_key":"KEY"},
				"known_hosts":["forgejo ssh-ed25519 AAAA"]}`)
		}
	})

	job, ok, err := c.Claim(ctx, "houston-runner-1", 25)
	if err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	want := Job{
		Deploy:     Deploy{ID: 7, Number: 3, Token: "tok", TookOver: 2},
		SHA:        strings.Repeat("a", 40),
		Ref:        "refs/heads/main",
		Project:    JobProject{Name: "garage", RepoURL: "git@forgejo:houston/garage.git", Branch: "main", ComposePath: "compose.yml", DeployKey: "KEY"},
		KnownHosts: []string{"forgejo ssh-ed25519 AAAA"},
	}
	if !reflect.DeepEqual(job, want) {
		t.Errorf("job =\n%#v\nwant\n%#v", job, want)
	}

	answer = http.StatusNoContent
	if _, ok, err := c.Claim(ctx, "houston-runner-1", 25); ok || err != nil {
		t.Errorf("204: ok=%v err=%v", ok, err)
	}
	if _, _, err := New(c.URL, "wrong").Claim(ctx, "houston-runner-1", 25); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("wrong token: %v", err)
	}
}

func TestClientSnapshots(t *testing.T) {
	ctx := context.Background()
	var tokens []string
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		tokens = append(tokens, r.Header.Get("X-Houston-Deploy-Token"))
		switch r.Method + " " + r.URL.Path {
		case "POST /api/deploys/9/snapshot":
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"id":21,"status":"queued"}`)
		case "GET /api/deploys/9/snapshot":
			io.WriteString(w, `{"id":21,"status":"go","snapshot_id":"5c5edd4c`+strings.Repeat("0", 56)+`","sha":"`+strings.Repeat("a", 40)+`","bytes":410000000}`)
		case "POST /api/deploys/10/snapshot":
			io.WriteString(w, `{"status":"skipped","error":"nothing deployed yet"}`)
		case "POST /api/deploys/11/snapshot":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"no backup storage yet (finish setup's storage step)"}`)
		case "POST /api/deploys/12/snapshot":
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":"that token isn't this deploy's"}`)
		}
	})

	s, err := c.Snapshot(ctx, Deploy{ID: 9, Token: "t9"})
	if err != nil || s.ID != 21 || s.Status != "queued" {
		t.Errorf("Snapshot = %+v, %v", s, err)
	}
	s, err = c.SnapshotStatus(ctx, Deploy{ID: 9, Token: "t9"})
	if err != nil || s.Status != "go" || s.Bytes != 410000000 || !strings.HasPrefix(s.SnapshotID, "5c5edd4c") || s.SHA != strings.Repeat("a", 40) {
		t.Errorf("SnapshotStatus = %+v, %v", s, err)
	}
	if !reflect.DeepEqual(tokens, []string{"t9", "t9"}) {
		t.Errorf("deploy tokens sent = %v", tokens)
	}
	if s, err := c.Snapshot(ctx, Deploy{ID: 10, Token: "t"}); err != nil || s.Status != "skipped" || s.Error != "nothing deployed yet" {
		t.Errorf("first deploy: %+v, %v", s, err)
	}
	if _, err := c.Snapshot(ctx, Deploy{ID: 11, Token: "t"}); err == nil || !strings.Contains(err.Error(), "no backup storage yet") {
		t.Errorf("no storage: %v", err)
	}
	if _, err := c.Snapshot(ctx, Deploy{ID: 12, Token: "t"}); err == nil || !strings.Contains(err.Error(), "isn't this deploy's") {
		t.Errorf("wrong token: %v", err)
	}
}

func TestDeployRunConflictIsTakenOver(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"error":"restore #4 is no longer in flight"}`))
	})
	d := Deploy{ID: 9, Token: "t"}
	for name, call := range map[string]func() (Snapshot, error){
		"snapshot":     func() (Snapshot, error) { return c.Snapshot(context.Background(), d) },
		"restore data": func() (Snapshot, error) { return c.RestoreData(context.Background(), d) },
		"status":       func() (Snapshot, error) { return c.RestoreDataStatus(context.Background(), d) },
	} {
		if _, err := call(); !errors.Is(err, ErrTakenOver) || !strings.Contains(err.Error(), "no longer in flight") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestClaimCarriesARestore(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		io.WriteString(w, `{"deploy":{"id":9,"number":3,"token":"tok","sha":"`+strings.Repeat("a", 40)+`","ref":"refs/restore/400d8788","took_over":null,
			"kind":"restore","generation":2,"previous_generation":1,"previous_accessories":["spike-db"],
			"previous_volumes":["spike_data"],"previous_databases":["spike-db"]},
			"project":{"name":"spike"},"known_hosts":[]}`)
	})
	job, ok, err := c.Claim(context.Background(), "houston-runner-1", 0)
	if err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	want := Deploy{ID: 9, Number: 3, Token: "tok", Kind: "restore", Generation: 2, PreviousGeneration: 1,
		PreviousAccessories: []string{"spike-db"}, PreviousVolumes: []string{"spike_data"}, PreviousDatabases: []string{"spike-db"}}
	if !reflect.DeepEqual(job.Deploy, want) || job.Ref != "refs/restore/400d8788" || job.SHA != strings.Repeat("a", 40) {
		t.Errorf("job = %+v", job)
	}
}

func TestRestoreSyncCarriesItsToken(t *testing.T) {
	var tokens []string
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		tokens = append(tokens, r.Header.Get("X-Houston-Deploy-Token"))
		if _, sent := body["DeployToken"]; sent {
			t.Errorf("the token is in the body: %v", body)
		}
		io.WriteString(w, `{"project":"shop","host":"shop.svnmns.com","generation":1}`)
	})
	var claims []any
	c = server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		tokens = append(tokens, r.Header.Get("X-Houston-Deploy-Token"))
		claims = append(claims, body["claimed_deploy"])
		if _, sent := body["DeployToken"]; sent {
			t.Errorf("the token is in the body: %v", body)
		}
		io.WriteString(w, `{"project":"shop","host":"shop.svnmns.com","generation":1}`)
	})
	c.Sync(context.Background(), SyncRequest{Name: "shop", RestoreDeploy: 9, DeployToken: "tok"})
	c.Sync(context.Background(), SyncRequest{Name: "shop"})
	c.Sync(context.Background(), SyncRequest{Name: "shop", ClaimedDeploy: 12, DeployToken: "claim-tok"})
	if !reflect.DeepEqual(tokens, []string{"tok", "", "claim-tok"}) {
		t.Errorf("tokens %q", tokens)
	}
	if claims[2] != float64(12) || claims[1] != nil {
		t.Errorf("claimed_deploy %v", claims)
	}
}

func TestSyncHostsWarningsAndDefaultSubdomain(t *testing.T) {
	ctx := context.Background()
	var gotDefault any
	var sentDefault bool
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		gotDefault, sentDefault = body["default_subdomain"]
		io.WriteString(w, `{"project":"shop","host":"shop.example.com","hosts":["shop.example.com","www.shop.example.com"],"dns":"per_host","domains":{"shop.example.com":{"state":"DNS OK","reason":null}},"warnings":["x-houston.domains is ignored after initial setup"],"generation":3}`)
	})

	off := false
	res, err := c.Sync(ctx, SyncRequest{Name: "shop", Domains: []string{"shop.example.com"}, DefaultSubdomain: &off})
	if err != nil {
		t.Fatal(err)
	}
	if !sentDefault || gotDefault != false {
		t.Errorf("default_subdomain sent = %v (%v), want false", sentDefault, gotDefault)
	}
	want := SyncResult{
		Generation: 3,
		Project:    "shop",
		Host:       "shop.example.com",
		Hosts:      []string{"shop.example.com", "www.shop.example.com"},
		DNS:        "per_host",
		Domains:    map[string]DomainState{"shop.example.com": {State: "DNS OK"}},
		Warnings:   []string{"x-houston.domains is ignored after initial setup"},
	}
	if !reflect.DeepEqual(res, want) {
		t.Errorf("Sync = %#v\nwant %#v", res, want)
	}
}

func TestHandoverUsesTimeoutLongerThanDefaultClient(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if r.Method+" "+r.URL.Path == "POST /api/deploys/9/handover" {
			time.Sleep(40 * time.Millisecond)
			io.WriteString(w, `{"handed_over":["shop.example.com"]}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	c.http.Timeout = 15 * time.Millisecond

	moved, err := c.Handover(context.Background(), Deploy{ID: 9, Token: "t"})
	if err != nil || !reflect.DeepEqual(moved, []string{"shop.example.com"}) {
		t.Fatalf("Handover = %v, %v, want success using longer handover timeout", moved, err)
	}
}

func TestClientHandoverStatusAndRefusedError(t *testing.T) {
	ctx := context.Background()
	c := server(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/deploys/9/handover":
			w.WriteHeader(http.StatusUnprocessableEntity)
			io.WriteString(w, `{"error":"kamal-proxy didn't move the hosts: conflict"}`)
		case "GET /api/deploys/9/handover":
			io.WriteString(w, `{"handed_over":["shop.example.com"],"handed_over_at":"2026-12-26T12:00:00Z"}`)
		case "GET /api/deploys/10/handover":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"copy #1 is no longer in flight"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, err := c.Handover(ctx, Deploy{ID: 9, Token: "t"})
	var refused *RefusedError
	if !errors.As(err, &refused) || !strings.Contains(refused.Message, "conflict") {
		t.Fatalf("422 Handover err = %T %v, want *RefusedError", err, err)
	}

	st, err := c.HandoverStatus(ctx, Deploy{ID: 9, Token: "t"})
	if err != nil || st.HandedOverAt == nil || !reflect.DeepEqual(st.HandedOver, []string{"shop.example.com"}) {
		t.Fatalf("HandoverStatus = %+v, %v", st, err)
	}

	if _, err := c.HandoverStatus(ctx, Deploy{ID: 10, Token: "t"}); !errors.Is(err, ErrTakenOver) {
		t.Fatalf("409 HandoverStatus = %v, want ErrTakenOver", err)
	}
}
