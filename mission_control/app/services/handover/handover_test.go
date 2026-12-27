package handover_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scttymn/gantry/crypt"
	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/backup"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare/cloudflaretest"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd/dockercmdtest"
	"github.com/scttymn/houston/mission_control/app/services/domains"
	"github.com/scttymn/houston/mission_control/app/services/handover"
	"github.com/scttymn/houston/mission_control/app/services/registry"
	"github.com/scttymn/houston/mission_control/app/services/removal"
	"github.com/scttymn/houston/mission_control/test"
)

const (
	oldTarget = "91f46ac53058:80"
	newTarget = "6a8c0ce49a59:80"
)

func service(name string, hosts []string, target, health string) map[string]any {
	return map[string]any{"name": name, "options": map[string]any{"hosts": hosts, "path_prefixes": []string{"/"}, "tls_enabled": false},
		"target_options": map[string]any{
			"health_check_config": map[string]any{"path": health, "port": 0, "interval": 1_000_000_000, "timeout": 5_000_000_000, "host": ""},
			"response_timeout":    30_000_000_000, "buffer_requests": true, "buffer_responses": true, "max_memory_buffer_size": 1_048_576,
			"max_request_body_size": 0, "max_response_body_size": 0, "log_request_headers": []string{"Cache-Control", "User-Agent"},
			"log_response_headers": nil, "forward_headers": true},
		"active_targets": []string{target}}
}

func both() []map[string]any {
	return []map[string]any{service("equip-go-web", []string{"equip-go.svnmns.com", "equip.svnmns.com", "equipping.com"}, oldTarget, "/up"),
		service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/health")}
}

type world struct {
	db     *db.DB
	docker *dockercmdtest.Fake
	cf     *cloudflaretest.Fake
	h      handover.Handover
	copy   models.ProjectCopy
	to     models.Project
}

func setUp(t *testing.T, state []map[string]any, refused bool) *world {
	t.Helper()
	keys, _ := crypt.ParseKeys(crypt.NewKey())
	crypt.Use(keys...)
	t.Cleanup(func() { crypt.Use() })
	w := &world{db: test.DB(t), docker: &dockercmdtest.Fake{}, cf: cloudflaretest.New(t)}
	must := func(q string, args ...any) {
		if _, err := w.db.Write.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO installations (id, base_domain, cloudflare_zone_id, cloudflare_account_id, tunnel_id, cloudflare_api_token, cloudflare_connected_at)
		VALUES (1, 'svnmns.com', 'zbase', 'acct', 'tun', ?, CURRENT_TIMESTAMP)`, crypt.Of("cf-token"))
	must(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES
		(1, 'equip-go', 'web', '["web"]', '["equip.svnmns.com","equipping.com"]', '/up', 80),
		(2, 'equip', 'web', '["web"]', '["equipping.com"]', '/health', 80)`)
	must(`INSERT INTO project_copies (id, project_id, from_project_id, from_name, to_name, sha, requested_by, status)
		VALUES (1, 2, 1, 'equip-go', 'equip', 'aaa', 'admin', 'running')`)
	w.cf.Zone("zbase", "svnmns.com", "active")
	w.cf.Zone("zeq", "equipping.com", "active")
	w.cf.Record("zbase", cloudflare.Record{Name: "equip.svnmns.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:equip-go"})
	w.cf.Record("zeq", cloudflare.Record{Name: "equipping.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:equip-go"})
	raw, _ := json.Marshal(state)
	w.docker.On(dockercmdtest.OK(string(raw)), "exec", "kamal-proxy", "cat")
	if refused {
		w.docker.On(dockercmdtest.Fail(1, "Error: host settings conflict with another service"), "exec", "kamal-proxy", "sh")
	}
	q := models.New(w.db.Read)
	inst, _ := q.CurrentInstallation(context.Background())
	w.h = handover.Handover{DB: w.db, Docker: w.docker, Installation: inst, Cloudflare: w.cf.URL}
	w.load(t)
	return w
}

func (w *world) load(t *testing.T) {
	t.Helper()
	q := models.New(w.db.Read)
	var err error
	if w.copy, err = q.CopyByID(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if w.to, err = q.ProjectByID(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
}

func (w *world) scripts() []string {
	var out []string
	for _, c := range w.docker.Calls() {
		if len(c.Args) > 3 && slices.Equal(c.Args[:3], []string{"exec", "kamal-proxy", "sh"}) {
			out = append(out, c.Args[len(c.Args)-1])
		}
	}
	return out
}

func (w *world) comment(zone string) string {
	return w.cf.Records(zone)[0].Comment
}

func matches(t *testing.T, pattern, s string) {
	t.Helper()
	if !regexp.MustCompile(pattern).MatchString(s) {
		t.Errorf("%q doesn't match %s", s, pattern)
	}
}

func TestForward(t *testing.T) {
	w := setUp(t, both(), false)
	moved, err := w.h.Forward(context.Background(), w.copy, w.to)
	if err != nil || strings.Join(moved, " ") != "equip.svnmns.com equipping.com" {
		t.Fatalf("= %v, %v", moved, err)
	}
	scripts := w.scripts()
	if len(scripts) != 1 {
		t.Fatalf("scripts %q", scripts)
	}
	moves := strings.Split(scripts[0], " && ")
	if len(moves) != 4 {
		t.Fatalf("moves %q", moves)
	}
	matches(t, `^kamal-proxy deploy houston-handover --target `+newTarget+` --health-check-path /health `, moves[0])
	if strings.Contains(moves[0], "--host") {
		t.Errorf("the catch-all has a host: %s", moves[0])
	}
	matches(t, `^kamal-proxy deploy equip-go-web --target `+oldTarget+` --host equip-go\.svnmns\.com --health-check-path /up `, moves[1])
	if regexp.MustCompile(`equipping\.com|--host equip\.svnmns`).MatchString(moves[1]) {
		t.Errorf("the old project keeps a shared host: %s", moves[1])
	}
	matches(t, `^kamal-proxy deploy equip-web --target `+newTarget+` --host equip\.svnmns\.com --host equipping\.com --health-check-path /health `, moves[2])
	if strings.Contains(moves[2], "houston-copy.invalid") {
		t.Errorf("the placeholder stays: %s", moves[2])
	}
	if moves[3] != "kamal-proxy remove houston-handover" {
		t.Errorf("last %q", moves[3])
	}
	for _, move := range moves[1:3] {
		if !strings.Contains(move, "--health-check-interval 1000ms --health-check-timeout 5000ms --target-timeout 30000ms --buffer-requests --buffer-responses") ||
			!strings.HasSuffix(move, "--log-request-header Cache-Control --log-request-header User-Agent --forward-headers=true") {
			t.Errorf("options %s", move)
		}
		if strings.Contains(move, "--force") {
			t.Errorf("--force: %s", move)
		}
	}
	if w.comment("zbase") != "managed-by:houston project:equip" || w.comment("zeq") != "managed-by:houston project:equip" {
		t.Errorf("records %+v %+v", w.cf.Records("zbase"), w.cf.Records("zeq"))
	}
	w.load(t)
	if strings.Join(w.copy.HandedOver.V, " ") != "equip.svnmns.com equipping.com" || !w.copy.HandedOverAt.Valid {
		t.Errorf("copy %+v", w.copy)
	}
}

func TestForwardPlaceholder(t *testing.T) {
	w := setUp(t, []map[string]any{service("equip-go-web", []string{"equip.svnmns.com", "equipping.com"}, oldTarget, "/up"),
		service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/up")}, false)
	if _, err := w.h.Forward(context.Background(), w.copy, w.to); err != nil {
		t.Fatal(err)
	}
	matches(t, `kamal-proxy deploy equip-go-web --target `+oldTarget+` --host equip-go\.houston-copy\.invalid `, w.scripts()[0])
}

func TestForwardNothingShared(t *testing.T) {
	w := setUp(t, []map[string]any{service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
		service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/up")}, false)
	w.db.Write.Exec(`UPDATE projects SET domains = '[]'`)
	w.load(t)
	moved, err := w.h.Forward(context.Background(), w.copy, w.to)
	if err != nil || len(moved) != 0 || moved == nil {
		t.Fatalf("= %#v, %v", moved, err)
	}
	moves := strings.Split(w.scripts()[0], " && ")
	if len(moves) != 1 {
		t.Fatalf("moves %q", moves)
	}
	matches(t, `^kamal-proxy deploy equip-web --target `+newTarget+` --host equip\.svnmns\.com `, moves[0])
	if calls := w.cf.Calls(); len(calls) != 0 {
		t.Errorf("Cloudflare was asked %q", calls)
	}
}

func TestForwardRefused(t *testing.T) {
	w := setUp(t, both(), true)
	_, err := w.h.Forward(context.Background(), w.copy, w.to)
	var failed handover.Failed
	if !errors.As(err, &failed) || !strings.Contains(err.Error(), "host settings conflict") {
		t.Fatalf("= %v", err)
	}
	scripts := w.scripts()
	back := scripts[len(scripts)-1]
	if len(scripts) != 2 || !strings.Contains(back, "kamal-proxy remove houston-handover") {
		t.Fatalf("scripts %q", scripts)
	}
	matches(t, `kamal-proxy deploy equip-go-web --target `+oldTarget+` --host equip-go\.svnmns\.com --host equip\.svnmns\.com --host equipping\.com `, back)
	if strings.Index(back, "deploy equip-web") > strings.Index(back, "deploy equip-go-web") {
		t.Errorf("order %s", back)
	}
	if w.comment("zbase") != "managed-by:houston project:equip-go" || len(w.cf.Calls()) != 0 {
		t.Errorf("Cloudflare %q", w.cf.Calls())
	}
	w.load(t)
	if w.copy.HandedOverAt.Valid {
		t.Error("handed over")
	}
}

func TestForwardRecordRefused(t *testing.T) {
	w := setUp(t, both(), false)
	w.cf.FailCall("PATCH /zones/zeq/dns_records/rec2", "Authentication error")
	_, err := w.h.Forward(context.Background(), w.copy, w.to)
	var failed handover.Failed
	if !errors.As(err, &failed) || err.Error() != "Cloudflare said no while moving the hosts' records: Authentication error" {
		t.Fatalf("= %v", err)
	}
	scripts := w.scripts()
	if len(scripts) != 2 {
		t.Fatalf("scripts %q", scripts)
	}
	matches(t, `kamal-proxy deploy equip-go-web --target `+oldTarget+` --host equip-go\.svnmns\.com --host equip\.svnmns\.com --host equipping\.com `, scripts[1])
	if w.comment("zbase") != "managed-by:houston project:equip-go" {
		t.Errorf("record %+v", w.cf.Records("zbase"))
	}
	w.load(t)
	if w.copy.HandedOverAt.Valid {
		t.Error("handed over")
	}
}

func TestForwardOthersRecord(t *testing.T) {
	w := setUp(t, both(), false)
	rec := w.cf.Records("zeq")[0]
	w.cf.Client().Patch(context.Background(), "/zones/zeq/dns_records/"+rec.ID, map[string]string{"comment": "someone else's"}, nil)
	if _, err := w.h.Forward(context.Background(), w.copy, w.to); err != nil {
		t.Fatal(err)
	}
	if w.comment("zeq") != "someone else's" || w.comment("zbase") != "managed-by:houston project:equip" {
		t.Errorf("records %+v %+v", w.cf.Records("zbase"), w.cf.Records("zeq"))
	}
}

func TestBack(t *testing.T) {
	w := setUp(t, []map[string]any{service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
		service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up")}, false)
	w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP`)
	for _, zone := range []string{"zbase", "zeq"} {
		rec := w.cf.Records(zone)[0]
		rec.Comment = "managed-by:houston project:equip"
		w.cf.Client().Patch(context.Background(), "/zones/"+zone+"/dns_records/"+rec.ID, map[string]string{"comment": rec.Comment}, nil)
	}
	w.load(t)
	if err := w.h.Back(context.Background(), w.copy); err != nil {
		t.Fatal(err)
	}
	moves := strings.Split(w.scripts()[0], " && ")
	matches(t, `^kamal-proxy deploy houston-handover --target `+oldTarget+` `, moves[0])
	matches(t, `^kamal-proxy deploy equip-web --target `+newTarget+` --host equip\.houston-copy\.invalid `, moves[1])
	matches(t, `^kamal-proxy deploy equip-go-web --target `+oldTarget+` --host equip-go\.svnmns\.com --host equip\.svnmns\.com --host equipping\.com `, moves[2])
	if w.comment("zbase") != "managed-by:houston project:equip-go" || w.comment("zeq") != "managed-by:houston project:equip-go" {
		t.Errorf("records %+v %+v", w.cf.Records("zbase"), w.cf.Records("zeq"))
	}
	w.load(t)
	if len(w.copy.HandedOver.V) != 0 || w.copy.HandedOverAt.Valid {
		t.Errorf("copy %+v", w.copy)
	}
}

func TestBackGone(t *testing.T) {
	w := setUp(t, []map[string]any{service("equip-web", []string{"equip.svnmns.com"}, newTarget, "/up")}, false)
	err := w.h.Back(context.Background(), w.copy)
	if err == nil || err.Error() != "equip-go-web isn't in kamal-proxy any more: its container is gone" {
		t.Errorf("= %v", err)
	}
}

func TestForwardOptions(t *testing.T) {
	old := service("equip-go-web", []string{"equip-go.svnmns.com", "equip.svnmns.com"}, oldTarget, "/up")
	options := old["target_options"].(map[string]any)
	options["max_memory_buffer_size"] = 2_097_152
	options["max_request_body_size"] = 10_485_760
	options["log_request_headers"] = []string{"X-Weird Header"}
	options["forward_headers"] = false
	options["health_check_config"].(map[string]any)["port"] = 3000
	options["health_check_config"].(map[string]any)["host"] = "equip.internal"
	w := setUp(t, []map[string]any{old, service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/up")}, false)
	if _, err := w.h.Forward(context.Background(), w.copy, w.to); err != nil {
		t.Fatal(err)
	}
	moves := strings.Split(w.scripts()[0], " && ")
	want := "kamal-proxy deploy equip-go-web --target " + oldTarget + " --host equip-go.svnmns.com --health-check-path /up --health-check-port 3000 " +
		"--health-check-host equip.internal --health-check-interval 1000ms --health-check-timeout 5000ms --target-timeout 30000ms " +
		"--buffer-requests --buffer-responses --buffer-memory 2097152 --max-request-body 10485760 --log-request-header 'X-Weird Header' --forward-headers=false"
	if moves[1] != want {
		t.Errorf("= %s\nwant %s", moves[1], want)
	}
	if strings.Contains(moves[2], "--buffer-memory") {
		t.Errorf("%s", moves[2])
	}
}

func TestForwardSkipsRecordsWhenAutoConfigOff(t *testing.T) {
	w := setUp(t, both(), false)
	w.db.Write.Exec(`UPDATE projects SET cloudflare_auto_config = 0 WHERE id = 2`)
	w.load(t)
	moved, err := w.h.Forward(context.Background(), w.copy, w.to)
	if err != nil || strings.Join(moved, " ") != "equip.svnmns.com equipping.com" {
		t.Fatalf("= %v, %v", moved, err)
	}
	if calls := w.cf.Calls(); len(calls) != 0 {
		t.Errorf("Cloudflare called with auto-config off: %v", calls)
	}
	if w.comment("zbase") != "managed-by:houston project:equip-go" || w.comment("zeq") != "managed-by:houston project:equip-go" {
		t.Errorf("records mutated: %+v %+v", w.cf.Records("zbase"), w.cf.Records("zeq"))
	}
}

func TestBackSkipsRecordsWhenAutoConfigOff(t *testing.T) {
	ctx := context.Background()

	t.Run("copy project auto-config off reconciles returned records to source", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '[]', cloudflare_auto_config = 1 WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET cloudflare_auto_config = 0, domain_states = '{"equipping.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"}}' WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP`)
		for _, zone := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(zone)[0]
			if err := w.cf.Client().Patch(ctx, "/zones/"+zone+"/dns_records/"+rec.ID, map[string]string{"comment": "managed-by:houston project:equip"}, nil); err != nil {
				t.Fatal(err)
			}
		}
		w.load(t)

		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatal(err)
		}
		moves := strings.Split(w.scripts()[0], " && ")
		matches(t, `^kamal-proxy deploy equip-go-web --target `+oldTarget+` --host equip-go\.svnmns\.com --host equip\.svnmns\.com --host equipping\.com `, moves[2])
		if w.comment("zbase") != "managed-by:houston project:equip-go" || w.comment("zeq") != "managed-by:houston project:equip-go" {
			t.Errorf("records not reconciled to source: zbase=%+v zeq=%+v", w.cf.Records("zbase"), w.cf.Records("zeq"))
		}
		from, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if st := from.DomainStates.V["equipping.com"]; st.State != "DNS OK" {
			t.Errorf("source domain_states[equipping.com] = %+v, want DNS OK", st)
		}
		w.load(t)
		if len(w.copy.HandedOver.V) != 0 || w.copy.HandedOverAt.Valid {
			t.Errorf("copy not cleared: %+v", w.copy)
		}
	})

	t.Run("source project auto-config off", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP`)
		w.db.Write.Exec(`UPDATE projects SET domains = '[]', cloudflare_auto_config = 0 WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET cloudflare_auto_config = 1, domain_states = '{"equipping.com":{"state":"DNS OK"}}' WHERE id = 2`)
		for _, zone := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(zone)[0]
			if err := w.cf.Client().Patch(ctx, "/zones/"+zone+"/dns_records/"+rec.ID, map[string]string{"comment": "managed-by:houston project:equip"}, nil); err != nil {
				t.Fatal(err)
			}
		}
		w.load(t)
		callsBefore := len(w.cf.Calls())

		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatal(err)
		}
		moves := strings.Split(w.scripts()[0], " && ")
		matches(t, `^kamal-proxy deploy equip-go-web --target `+oldTarget+` --host equip-go\.svnmns\.com --host equip\.svnmns\.com --host equipping\.com `, moves[2])
		if calls := w.cf.Calls()[callsBefore:]; len(calls) != 0 {
			t.Errorf("Cloudflare called with source auto-config off: %v", calls)
		}
		from, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if st := from.DomainStates.V["equipping.com"]; st.State != "MANUAL" || !strings.Contains(st.Reason, "auto-config is off") {
			t.Errorf("source domain_states[equipping.com] = %+v, want MANUAL with auto-config off reason", st)
		}
		if st := from.DomainStates.V["equip.svnmns.com"]; st.State != "MANUAL" || !strings.Contains(st.Reason, "auto-config is off") {
			t.Errorf("source domain_states[equip.svnmns.com] = %+v, want MANUAL with auto-config off reason", st)
		}
		w.load(t)
		if len(w.copy.HandedOver.V) != 0 || w.copy.HandedOverAt.Valid {
			t.Errorf("copy not cleared: %+v", w.copy)
		}
	})
}

func TestCopyHandoverDomainOwnershipScenarios(t *testing.T) {
	ctx := context.Background()

	setupCopy := func(t *testing.T) (*world, domains.Manager) {
		t.Helper()
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com", "example.com", "www.example.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/health"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '["example.com","www.example.com"]' WHERE id IN (1, 2)`)
		w.db.Write.Exec(`INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at) VALUES (1, 1, 'go', 'aaa', 'main', CURRENT_TIMESTAMP), (2, 1, 'go', 'bbb', 'main', CURRENT_TIMESTAMP)`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go' WHERE id = 1`)
		w.cf.Zone("zex", "example.com", "active")
		w.cf.Record("zex", cloudflare.Record{Name: "example.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:equip-go"})
		w.cf.Record("zex", cloudflare.Record{Name: "www.example.com", Type: "CNAME", Content: "tun.cfargotunnel.com", Proxied: true, Comment: "managed-by:houston project:equip-go"})
		w.load(t)
		moved, err := w.h.Forward(ctx, w.copy, w.to)
		if err != nil || !slices.Equal(moved, []string{"example.com", "www.example.com"}) {
			t.Fatalf("Forward = %v, %v", moved, err)
		}
		w.load(t)
		postState, _ := json.Marshal([]map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "example.com", "www.example.com"}, newTarget, "/health"),
		})
		w.docker.On(dockercmdtest.OK(string(postState)), "exec", "kamal-proxy", "cat")
		mgr := domains.Manager{DB: w.db, Docker: w.docker, Cloudflare: w.cf.URL}
		return w, mgr
	}

	t.Run("old project domain mutations succeed without handed-over host conflicts", func(t *testing.T) {
		w, mgr := setupCopy(t)
		oldProj, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(oldProj.Domains.V) != 0 {
			t.Fatalf("source still lists handed-over domains: %v", oldProj.Domains.V)
		}

		updated, err := mgr.AddDomain(ctx, 1, "new.example.com")
		if err != nil {
			t.Fatalf("AddDomain on old project failed: %v", err)
		}
		if !slices.Equal(updated.Domains.V, []string{"new.example.com"}) {
			t.Errorf("old domains = %v", updated.Domains.V)
		}
		calls := w.docker.Ran()
		last := calls[len(calls)-1]
		if strings.Contains(last, "--host example.com") || strings.Contains(last, "--host www.example.com") {
			t.Errorf("old project sent handed-over hosts to kamal-proxy: %s", last)
		}
		if !strings.Contains(last, "--host equip-go.svnmns.com") || !strings.Contains(last, "--host new.example.com") {
			t.Errorf("old project kamal-proxy call = %s", last)
		}
	})

	t.Run("new project can remove and re-add a handed-over domain", func(t *testing.T) {
		w, mgr := setupCopy(t)
		if _, err := mgr.RemoveDomain(ctx, 2, "example.com"); err != nil {
			t.Fatalf("RemoveDomain on copy failed: %v", err)
		}
		afterRemoveState, _ := json.Marshal([]map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "www.example.com"}, newTarget, "/health"),
		})
		w.docker.On(dockercmdtest.OK(string(afterRemoveState)), "exec", "kamal-proxy", "cat")

		updated, err := mgr.AddDomain(ctx, 2, "example.com")
		if err != nil {
			t.Fatalf("re-adding example.com on copy failed: %v", err)
		}
		if !slices.Contains(updated.Domains.V, "example.com") {
			t.Errorf("copy domains = %v, want example.com re-added", updated.Domains.V)
		}
	})

	t.Run("undo reconciles removed domain and recreates missing DNS record", func(t *testing.T) {
		w, mgr := setupCopy(t)
		if _, err := mgr.RemoveDomain(ctx, 2, "example.com"); err != nil {
			t.Fatalf("RemoveDomain on copy failed: %v", err)
		}
		for _, r := range w.cf.Records("zex") {
			if r.Name == "example.com" {
				t.Fatalf("example.com DNS record wasn't removed: %+v", r)
			}
		}
		afterRemoveState, _ := json.Marshal([]map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "www.example.com"}, newTarget, "/health"),
		})
		w.docker.On(dockercmdtest.OK(string(afterRemoveState)), "exec", "kamal-proxy", "cat")

		w.load(t)
		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatalf("Back failed: %v", err)
		}
		byName := map[string]cloudflare.Record{}
		for _, r := range w.cf.Records("zex") {
			byName[r.Name] = r
		}
		if rec, ok := byName["example.com"]; !ok || rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("example.com DNS not recreated for equip-go: %+v", byName)
		}
		if rec, ok := byName["www.example.com"]; !ok || rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("www.example.com DNS not moved back to equip-go: %+v", byName)
		}
		oldProj, _ := models.New(w.db.Read).ProjectByID(ctx, 1)
		if !slices.Contains(oldProj.Domains.V, "example.com") || !slices.Contains(oldProj.Domains.V, "www.example.com") {
			t.Errorf("old project domains after undo = %v, want both restored", oldProj.Domains.V)
		}
	})

	t.Run("undo skips host claimed by a third project", func(t *testing.T) {
		w, mgr := setupCopy(t)
		if _, err := mgr.RemoveDomain(ctx, 2, "example.com"); err != nil {
			t.Fatalf("RemoveDomain on copy failed: %v", err)
		}
		w.db.Write.Exec(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES (3, 'blog', 'web', '["web"]', '["example.com"]', '/up', 80)`)
		afterRemoveState, _ := json.Marshal([]map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "www.example.com"}, newTarget, "/health"),
		})
		w.docker.On(dockercmdtest.OK(string(afterRemoveState)), "exec", "kamal-proxy", "cat")

		w.load(t)
		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatalf("Back failed: %v", err)
		}
		oldProj, _ := models.New(w.db.Read).ProjectByID(ctx, 1)
		if slices.Contains(oldProj.Domains.V, "example.com") || !slices.Contains(oldProj.Domains.V, "www.example.com") {
			t.Errorf("old project domains = %v, want only www.example.com (example.com belongs to blog)", oldProj.Domains.V)
		}
	})
}

func TestHandoverRespectsDomainLease(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("Forward fails when source project is leased", func(t *testing.T) {
		w := setUp(t, both(), false)
		w.h.LeaseWaitTimeout = 150 * time.Millisecond
		w.h.LeaseRetryEvery = 25 * time.Millisecond
		var lease models.DomainLease
		if err := w.db.Tx(ctx, func(tx *db.Tx) error {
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
		defer models.ReleaseDomainLease(w.db, lease)

		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "domains are being updated") {
			t.Fatalf("Forward while leased = %v, want Failed", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("Forward touched proxy/CF while leased: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})

	t.Run("Back fails when copy project is leased", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.h.LeaseWaitTimeout = 150 * time.Millisecond
		w.h.LeaseRetryEvery = 25 * time.Millisecond
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP`)
		w.load(t)
		var lease models.DomainLease
		if err := w.db.Tx(ctx, func(tx *db.Tx) error {
			var ok bool
			var err error
			lease, ok, err = models.AcquireDomainLease(ctx, models.New(tx), 2, now)
			if err != nil || !ok {
				t.Fatalf("acquire = %v, %v", ok, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		defer models.ReleaseDomainLease(w.db, lease)

		err := w.h.Back(ctx, w.copy)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "domains are being updated") {
			t.Fatalf("Back while leased = %v, want Failed", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("Back touched proxy/CF while leased: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})
}

type fakeHandoverProvider struct {
	transfers []string
}

func (f *fakeHandoverProvider) Configured() bool            { return true }
func (f *fakeHandoverProvider) Check(context.Context) error { return nil }
func (f *fakeHandoverProvider) PointDomain(context.Context, models.Project, string) models.DomainState {
	return models.DomainState{State: "DNS OK"}
}
func (f *fakeHandoverProvider) EnsureDomain(context.Context, models.Project, string) dns.PointResult {
	return dns.PointResult{State: models.DomainState{State: "DNS OK"}}
}
func (f *fakeHandoverProvider) RemoveDomain(context.Context, models.Project, string) (dns.RemoveResult, error) {
	return dns.RemoveResult{}, nil
}
func (f *fakeHandoverProvider) RestoreDomain(context.Context, models.Project, string, cloudflare.Record) error {
	return nil
}
func (f *fakeHandoverProvider) TransferDomain(_ context.Context, from, to, domain string) (dns.TransferResult, error) {
	f.transfers = append(f.transfers, from+"->"+to+":"+domain)
	return dns.TransferResult{Action: dns.TransferMoved}, nil
}
func (f *fakeHandoverProvider) RemoveProjectRecords(context.Context, *models.Queries, models.Project) ([]dns.RemovalEvent, error) {
	return nil, nil
}
func (f *fakeHandoverProvider) PointServiceHost(context.Context, string) models.DomainState {
	return models.DomainState{State: "DNS OK"}
}
func (f *fakeHandoverProvider) PushRoutes(context.Context, *models.Queries, dns.Services) error {
	return nil
}

func TestHandoverUsesCustomDNSProvider(t *testing.T) {
	w := setUp(t, both(), false)
	prov := &fakeHandoverProvider{}
	w.h.Provider = func(models.Installation) dns.Provider { return prov }

	if _, err := w.h.Forward(context.Background(), w.copy, w.to); err != nil {
		t.Fatal(err)
	}
	if len(w.cf.Calls()) != 0 {
		t.Errorf("bypassed Provider and called Cloudflare: %v", w.cf.Calls())
	}
	if !slices.Equal(prov.transfers, []string{"equip-go->equip:equip.svnmns.com", "equip-go->equip:equipping.com"}) {
		t.Errorf("transfers = %v", prov.transfers)
	}
}

func TestHandoverWaitsBrieflyForDomainLease(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("Forward waits for lease release", func(t *testing.T) {
		w := setUp(t, both(), false)
		var lease models.DomainLease
		if err := w.db.Tx(ctx, func(tx *db.Tx) error {
			var ok bool
			var err error
			lease, ok, err = models.AcquireDomainLease(ctx, models.New(tx), 2, now)
			if err != nil || !ok {
				t.Fatalf("acquire = %v, %v", ok, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(150 * time.Millisecond)
			_ = models.ReleaseDomainLease(w.db, lease)
		}()

		moved, err := w.h.Forward(ctx, w.copy, w.to)
		if err != nil || strings.Join(moved, " ") != "equip.svnmns.com equipping.com" {
			t.Fatalf("Forward while brief lease held = %v, %v", moved, err)
		}
	})

	t.Run("Back waits for lease release", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP`)
		w.load(t)
		var lease models.DomainLease
		if err := w.db.Tx(ctx, func(tx *db.Tx) error {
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
		go func() {
			time.Sleep(150 * time.Millisecond)
			_ = models.ReleaseDomainLease(w.db, lease)
		}()

		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatalf("Back while brief lease held = %v", err)
		}
	})
}

func TestHandoverMaintenanceRoutesRollback(t *testing.T) {
	ctx := context.Background()
	services := dns.Services{MissionControl: "http://mc:8080", Apps: "http://proxy:80"}

	t.Run("Forward rolls back DB, DNS, proxy, and routes when PushRoutes fails", func(t *testing.T) {
		w := setUp(t, both(), false)
		w.h.Services = services
		w.db.Write.Exec(`UPDATE projects SET maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.cf.FailCall("PUT /accounts/acct/cfd_tunnel/tun/configurations", "tunnel down")

		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "maintenance routes") {
			t.Fatalf("Forward err = %v, want Failed maintenance routes", err)
		}
		w.load(t)
		if w.copy.HandedOverAt.Valid || len(w.copy.HandedOver.V) != 0 {
			t.Errorf("project_copies not rolled back: %+v", w.copy)
		}
		from, _ := models.New(w.db.Read).ProjectByID(ctx, 1)
		if !slices.Equal(from.Domains.V, []string{"equip.svnmns.com", "equipping.com"}) {
			t.Errorf("source domains not rolled back: %v", from.Domains.V)
		}
		if w.comment("zbase") != "managed-by:houston project:equip-go" || w.comment("zeq") != "managed-by:houston project:equip-go" {
			t.Errorf("DNS records not rolled back: %+v %+v", w.cf.Records("zbase"), w.cf.Records("zeq"))
		}
		if len(w.scripts()) != 2 {
			t.Errorf("kamal-proxy not rolled back: scripts=%q", w.scripts())
		}
	})

	t.Run("Back rolls back DB, DNS, proxy, and routes when PushRoutes fails", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.h.Services = services
		w.db.Write.Exec(`UPDATE projects SET domains = '[]', maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP`)
		for _, zone := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(zone)[0]
			w.cf.Client().Patch(ctx, "/zones/"+zone+"/dns_records/"+rec.ID, map[string]string{"comment": "managed-by:houston project:equip"}, nil)
		}
		w.load(t)
		w.cf.FailCall("PUT /accounts/acct/cfd_tunnel/tun/configurations", "tunnel down")

		err := w.h.Back(ctx, w.copy)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "maintenance routes") {
			t.Fatalf("Back err = %v, want Failed maintenance routes", err)
		}
		w.load(t)
		if !w.copy.HandedOverAt.Valid || !slices.Equal(w.copy.HandedOver.V, []string{"equip.svnmns.com", "equipping.com"}) {
			t.Errorf("project_copies not rolled back: %+v", w.copy)
		}
		from, _ := models.New(w.db.Read).ProjectByID(ctx, 1)
		to, _ := models.New(w.db.Read).ProjectByID(ctx, 2)
		if len(from.Domains.V) != 0 || !slices.Equal(to.Domains.V, []string{"equipping.com"}) {
			t.Errorf("projects not rolled back: from=%v to=%v", from.Domains.V, to.Domains.V)
		}
		if w.comment("zbase") != "managed-by:houston project:equip" || w.comment("zeq") != "managed-by:houston project:equip" {
			t.Errorf("DNS records not rolled back: %+v %+v", w.cf.Records("zbase"), w.cf.Records("zeq"))
		}
		if len(w.scripts()) != 2 {
			t.Errorf("kamal-proxy not rolled back: scripts=%q", w.scripts())
		}
	})
}

func TestForwardDomainOnlySourceNeverLeftWithZeroHostnames(t *testing.T) {
	ctx := context.Background()

	t.Run("turns default_subdomain back on without exposing it in kamal-proxy", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equipping.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/health"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com"]', default_subdomain = 0 WHERE id IN (1, 2)`)
		w.load(t)

		moved, err := w.h.Forward(ctx, w.copy, w.to)
		if err != nil || !slices.Equal(moved, []string{"equipping.com"}) {
			t.Fatalf("Forward = %v, %v", moved, err)
		}
		from, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if !from.DefaultSubdomain || len(from.Domains.V) != 0 || !slices.Equal(from.Hostnames("svnmns.com"), []string{"equip-go.svnmns.com"}) {
			t.Errorf("source after handover = default:%v domains:%v hostnames:%v, want fallback default_subdomain=true",
				from.DefaultSubdomain, from.Domains.V, from.Hostnames("svnmns.com"))
		}
		matches(t, `kamal-proxy deploy equip-go-web --target `+oldTarget+` --host equip-go\.houston-copy\.invalid `, w.scripts()[0])
	})

	t.Run("refuses before touching proxy or DNS if fallback default_subdomain is owned elsewhere", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equipping.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/health"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com"]', default_subdomain = 0 WHERE id IN (1, 2)`)
		w.db.Write.Exec(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES (3, 'blog', 'web', '["web"]', '["equip-go.svnmns.com"]', '/up', 80)`)
		w.load(t)

		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "equip-go.svnmns.com") || !strings.Contains(err.Error(), "blog") {
			t.Fatalf("Forward err = %v, want Failed naming equip-go.svnmns.com and blog", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("touched proxy/CF despite refusal: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})
}

func TestForwardTransfersDBIntersectionWhenSourceNeverServed(t *testing.T) {
	ctx := context.Background()
	w := setUp(t, []map[string]any{
		service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/health"),
	}, false)
	w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com"]' WHERE id IN (1, 2)`)
	w.load(t)

	moved, err := w.h.Forward(ctx, w.copy, w.to)
	if err != nil || !slices.Equal(moved, []string{"equipping.com"}) {
		t.Fatalf("Forward = %v, %v, want [equipping.com]", moved, err)
	}
	from, err := models.New(w.db.Read).ProjectByID(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(from.Domains.V) != 0 {
		t.Errorf("unserved source kept handed-over domains: %v", from.Domains.V)
	}
	w.load(t)
	if !slices.Equal(w.copy.HandedOver.V, []string{"equipping.com"}) || !w.copy.HandedOverAt.Valid {
		t.Errorf("copy = %+v, want handed_over=[equipping.com]", w.copy)
	}
	if w.comment("zeq") != "managed-by:houston project:equip" {
		t.Errorf("DNS comment = %q, want transferred to equip", w.comment("zeq"))
	}
}

func TestBackRefusesBusyDeploysAndRunningUpdate(t *testing.T) {
	ctx := context.Background()
	setupHandedOver := func(t *testing.T) *world {
		t.Helper()
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP`)
		w.load(t)
		return w
	}

	t.Run("source deploy in flight", func(t *testing.T) {
		w := setupHandedOver(t)
		w.db.Write.Exec(`INSERT INTO deploys (project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (1, 3, 'deploy', 'in_flight', 'aaa', 'main', CURRENT_TIMESTAMP)`)
		err := w.h.Back(ctx, w.copy)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "deploy #3") || !strings.Contains(err.Error(), "equip-go") {
			t.Fatalf("Back = %v, want Failed naming deploy #3 and equip-go", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("touched proxy/CF despite busy deploy: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})

	t.Run("source restore queued", func(t *testing.T) {
		w := setupHandedOver(t)
		w.db.Write.Exec(`INSERT INTO deploys (project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (1, 4, 'restore', 'queued', 'aaa', 'refs/restore/1', CURRENT_TIMESTAMP)`)
		err := w.h.Back(ctx, w.copy)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "restore #4") || !strings.Contains(err.Error(), "equip-go") {
			t.Fatalf("Back = %v, want Failed naming restore #4 and equip-go", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("touched proxy/CF despite queued restore: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})

	t.Run("copy deploy in flight", func(t *testing.T) {
		w := setupHandedOver(t)
		w.db.Write.Exec(`INSERT INTO deploys (project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (2, 2, 'deploy', 'in_flight', 'bbb', 'main', CURRENT_TIMESTAMP)`)
		err := w.h.Back(ctx, w.copy)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "deploy #2") || !strings.Contains(err.Error(), "equip") {
			t.Fatalf("Back = %v, want Failed naming deploy #2 and equip", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("touched proxy/CF despite copy deploy: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})

	t.Run("server update running", func(t *testing.T) {
		w := setupHandedOver(t)
		w.db.Write.Exec(`INSERT INTO server_updates (to_version, from_version, started_at, status) VALUES ('v0.6.0', 'v0.5.0', CURRENT_TIMESTAMP, 'running')`)
		err := w.h.Back(ctx, w.copy)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "updating") {
			t.Fatalf("Back = %v, want Failed naming updating", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("touched proxy/CF despite running update: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})
}

func TestForwardRefusesInFlightDeploysAndRunningUpdate(t *testing.T) {
	ctx := context.Background()

	t.Run("source deploy in flight", func(t *testing.T) {
		w := setUp(t, both(), false)
		w.h.DeployWaitTimeout = 80 * time.Millisecond
		w.h.LeaseRetryEvery = 20 * time.Millisecond
		w.db.Write.Exec(`INSERT INTO deploys (project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (1, 3, 'deploy', 'in_flight', 'aaa', 'main', CURRENT_TIMESTAMP)`)
		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "deploy #3") || !strings.Contains(err.Error(), "equip-go") {
			t.Fatalf("Forward = %v, want Failed naming deploy #3 and equip-go", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("touched proxy/CF despite source deploy: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})

	t.Run("source restore in flight", func(t *testing.T) {
		w := setUp(t, both(), false)
		w.h.DeployWaitTimeout = 80 * time.Millisecond
		w.h.LeaseRetryEvery = 20 * time.Millisecond
		w.db.Write.Exec(`INSERT INTO deploys (project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (1, 4, 'restore', 'in_flight', 'aaa', 'refs/restore/1', CURRENT_TIMESTAMP)`)
		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "restore #4") || !strings.Contains(err.Error(), "equip-go") {
			t.Fatalf("Forward = %v, want Failed naming restore #4 and equip-go", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("touched proxy/CF despite source restore: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})

	t.Run("allows copy's own in-flight deploy", func(t *testing.T) {
		w := setUp(t, both(), false)
		w.db.Write.Exec(`INSERT INTO deploys (id, project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (10, 2, 1, 'copy', 'in_flight', 'bbb', 'main', CURRENT_TIMESTAMP)`)
		w.db.Write.Exec(`UPDATE project_copies SET deploy_id = 10 WHERE id = 1`)
		w.load(t)
		moved, err := w.h.Forward(ctx, w.copy, w.to)
		if err != nil || !slices.Equal(moved, []string{"equip.svnmns.com", "equipping.com"}) {
			t.Fatalf("Forward with own copy deploy = %v, %v", moved, err)
		}
	})

	t.Run("refuses unrelated in-flight deploy on copy", func(t *testing.T) {
		w := setUp(t, both(), false)
		w.h.DeployWaitTimeout = 80 * time.Millisecond
		w.h.LeaseRetryEvery = 20 * time.Millisecond
		if _, err := w.db.Write.Exec(`INSERT INTO deploys (id, project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (10, 2, 1, 'copy', 'go', 'aaa', 'main', CURRENT_TIMESTAMP), (11, 2, 2, 'deploy', 'in_flight', 'bbb', 'main', CURRENT_TIMESTAMP)`); err != nil {
			t.Fatal(err)
		}
		if _, err := w.db.Write.Exec(`UPDATE project_copies SET deploy_id = 10 WHERE id = 1`); err != nil {
			t.Fatal(err)
		}
		w.load(t)
		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "deploy #2") || !strings.Contains(err.Error(), "equip") {
			t.Fatalf("Forward = %v, want Failed naming deploy #2 and equip", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("touched proxy/CF despite unrelated copy deploy: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})

	t.Run("server update running", func(t *testing.T) {
		w := setUp(t, both(), false)
		w.db.Write.Exec(`INSERT INTO server_updates (to_version, from_version, started_at, status) VALUES ('v0.6.0', 'v0.5.0', CURRENT_TIMESTAMP, 'running')`)
		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "updating") {
			t.Fatalf("Forward = %v, want Failed naming updating", err)
		}
		if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
			t.Errorf("touched proxy/CF despite running update: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
		}
	})
}

func timeoutAfterPatchProxy(t *testing.T, targetURL, patchPath string, failAlways bool) *httptest.Server {
	t.Helper()
	var patched atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		isTargetPatch := r.Method == http.MethodPatch && r.URL.Path == patchPath
		var patchNum int32
		if isTargetPatch {
			patchNum = patched.Add(1)
			if failAlways && patchNum >= 2 {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusGatewayTimeout)
				_, _ = rw.Write([]byte(`{"success":false,"errors":[{"code":1000,"message":"gateway timeout"}]}`))
				return
			}
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, targetURL+r.URL.RequestURI(), r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		var body bytes.Buffer
		_, _ = body.ReadFrom(resp.Body)
		if isTargetPatch && (failAlways || patchNum == 1) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusGatewayTimeout)
			_, _ = rw.Write([]byte(`{"success":false,"errors":[{"code":1000,"message":"gateway timeout"}]}`))
			return
		}
		for k, vals := range resp.Header {
			for _, v := range vals {
				rw.Header().Add(k, v)
			}
		}
		rw.WriteHeader(resp.StatusCode)
		_, _ = rw.Write(body.Bytes())
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHandoverTransferTimeoutAppliesPatchAndRollsBack(t *testing.T) {
	ctx := context.Background()

	t.Run("Forward rolls back uncertain timed-out PATCH so copy cleanup keeps live DNS", func(t *testing.T) {
		w := setUp(t, both(), false)
		proxy := timeoutAfterPatchProxy(t, w.cf.URL, "/zones/zeq/dns_records/rec2", false)
		w.h.Cloudflare = proxy.URL

		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "gateway timeout") {
			t.Fatalf("Forward = %v, want Failed gateway timeout", err)
		}
		if strings.Contains(err.Error(), "rollback failed") {
			t.Errorf("unexpected rollback failure: %v", err)
		}
		if w.comment("zbase") != "managed-by:houston project:equip-go" || w.comment("zeq") != "managed-by:houston project:equip-go" {
			t.Fatalf("DNS comments after rollback = zbase:%q zeq:%q, want both equip-go", w.comment("zbase"), w.comment("zeq"))
		}
		d := dns.DNS{Installation: w.h.Installation, API: w.cf.URL}
		if _, err := d.RemoveProjectRecords(ctx, models.New(w.db.Read), w.to); err != nil {
			t.Fatalf("RemoveProjectRecords: %v", err)
		}
		if len(w.cf.Records("zeq")) != 1 {
			t.Errorf("copy cleanup deleted live equipping.com record: %+v", w.cf.Records("zeq"))
		}
	})

	t.Run("Back rolls back uncertain timed-out PATCH to copy owner", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP`)
		for _, zone := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(zone)[0]
			w.cf.Client().Patch(ctx, "/zones/"+zone+"/dns_records/"+rec.ID, map[string]string{"comment": "managed-by:houston project:equip"}, nil)
		}
		w.load(t)
		proxy := timeoutAfterPatchProxy(t, w.cf.URL, "/zones/zeq/dns_records/rec2", false)
		w.h.Cloudflare = proxy.URL

		err := w.h.Back(ctx, w.copy)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "gateway timeout") {
			t.Fatalf("Back = %v, want Failed gateway timeout", err)
		}
		if strings.Contains(err.Error(), "rollback failed") {
			t.Errorf("unexpected rollback failure: %v", err)
		}
		if w.comment("zbase") != "managed-by:houston project:equip" || w.comment("zeq") != "managed-by:houston project:equip" {
			t.Fatalf("DNS comments after Back rollback = zbase:%q zeq:%q, want both equip", w.comment("zbase"), w.comment("zeq"))
		}
	})

	t.Run("Forward logs and returns rollback failure when reverse PATCH also fails", func(t *testing.T) {
		w := setUp(t, both(), false)
		proxy := timeoutAfterPatchProxy(t, w.cf.URL, "/zones/zeq/dns_records/rec2", true)
		w.h.Cloudflare = proxy.URL
		var logs bytes.Buffer
		w.h.Log = slog.New(slog.NewTextHandler(&logs, nil))

		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "rollback failed") || !strings.Contains(err.Error(), "equipping.com") {
			t.Fatalf("Forward = %v, want Failed mentioning rollback failed and equipping.com", err)
		}
		if !strings.Contains(logs.String(), "handover rollback failed") || !strings.Contains(logs.String(), "equipping.com") {
			t.Errorf("logs = %q, want handover rollback failed for equipping.com", logs.String())
		}
	})

	t.Run("Back logs and returns rollback failure when reverse PATCH also fails", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP`)
		for _, zone := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(zone)[0]
			w.cf.Client().Patch(ctx, "/zones/"+zone+"/dns_records/"+rec.ID, map[string]string{"comment": "managed-by:houston project:equip"}, nil)
		}
		w.load(t)
		proxy := timeoutAfterPatchProxy(t, w.cf.URL, "/zones/zeq/dns_records/rec2", true)
		w.h.Cloudflare = proxy.URL
		var logs bytes.Buffer
		w.h.Log = slog.New(slog.NewTextHandler(&logs, nil))

		err := w.h.Back(ctx, w.copy)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "rollback failed") || !strings.Contains(err.Error(), "equipping.com") {
			t.Fatalf("Back = %v, want Failed mentioning rollback failed and equipping.com", err)
		}
		if !strings.Contains(logs.String(), "handover rollback failed") || !strings.Contains(logs.String(), "equipping.com") {
			t.Errorf("logs = %q, want handover rollback failed for equipping.com", logs.String())
		}
	})

	t.Run("lookup error before PATCH skips rollback for unmutated host", func(t *testing.T) {
		w := setUp(t, both(), false)
		w.cf.FailCall("GET /zones/zeq/dns_records", "temporary read error")

		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || strings.Contains(err.Error(), "rollback failed") {
			t.Fatalf("Forward = %v, want Failed without rollback error", err)
		}
		if w.comment("zbase") != "managed-by:houston project:equip-go" {
			t.Errorf("zbase not rolled back: %q", w.comment("zbase"))
		}
		for _, call := range w.cf.Calls() {
			if strings.HasPrefix(call, "PATCH /zones/zeq/") {
				t.Errorf("patched zeq despite lookup error: %s", call)
			}
		}
	})
}

func TestForwardAndBackRestoreForcedDefaultSubdomain(t *testing.T) {
	ctx := context.Background()

	t.Run("marks fallback default subdomain NOT LIVE in Summary and restores default_subdomain=false on Back", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equipping.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/health"),
		}, false)
		w.db.Write.Exec(`UPDATE installations SET dns_mode = 'per_host' WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com"]', default_subdomain = 0 WHERE id IN (1, 2)`)
		w.db.Write.Exec(`INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at) VALUES (1, 1, 'go', 'aaa', 'main', CURRENT_TIMESTAMP), (2, 1, 'go', 'bbb', 'main', CURRENT_TIMESTAMP)`)
		inst, _ := models.New(w.db.Read).CurrentInstallation(ctx)
		w.h.Installation = inst
		w.load(t)

		moved, err := w.h.Forward(ctx, w.copy, w.to)
		if err != nil || !slices.Equal(moved, []string{"equipping.com"}) {
			t.Fatalf("Forward = %v, %v", moved, err)
		}
		from, _ := models.New(w.db.Read).ProjectByID(ctx, 1)
		if !from.DefaultSubdomain || len(from.Domains.V) != 0 {
			t.Fatalf("from after Forward = default:%v domains:%v", from.DefaultSubdomain, from.Domains.V)
		}
		if st := from.DomainStates.V["equip-go.svnmns.com"]; st.State != "NOT LIVE" {
			t.Errorf("from domain_states[equip-go.svnmns.com] = %+v, want NOT LIVE", st)
		}
		mgr := domains.Manager{DB: w.db, Docker: w.docker, Cloudflare: w.cf.URL}
		sumPerHost, err := mgr.Summary(ctx, inst, from)
		if err != nil || len(sumPerHost.Domains) != 1 || sumPerHost.Domains[0].State != "NOT LIVE" {
			t.Errorf("per_host Summary = %+v, %v, want NOT LIVE (not DNS OK)", sumPerHost.Domains, err)
		}
		wildcardInst := inst
		wildcardInst.DnsMode = "wildcard"
		sumWildcard, err := mgr.Summary(ctx, wildcardInst, from)
		if err != nil || len(sumWildcard.Domains) != 1 || sumWildcard.Domains[0].State != "NOT LIVE" {
			t.Errorf("wildcard Summary = %+v, %v, want NOT LIVE", sumWildcard.Domains, err)
		}

		postState, _ := json.Marshal([]map[string]any{
			service("equip-go-web", []string{"equip-go.houston-copy.invalid"}, oldTarget, "/up"),
			service("equip-web", []string{"equipping.com"}, newTarget, "/health"),
		})
		postDocker := &dockercmdtest.Fake{}
		postDocker.On(dockercmdtest.OK(string(postState)), "exec", "kamal-proxy", "cat")
		w.h.Docker = postDocker
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go' WHERE id = 1`)
		w.load(t)

		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatalf("Back = %v", err)
		}
		from, _ = models.New(w.db.Read).ProjectByID(ctx, 1)
		if from.DefaultSubdomain {
			t.Errorf("from.DefaultSubdomain = true after Back, want restored to false")
		}
		if !slices.Equal(from.Domains.V, []string{"equipping.com"}) {
			t.Errorf("from.Domains = %v, want [equipping.com]", from.Domains.V)
		}
		if _, has := from.DomainStates.V["equip-go.svnmns.com"]; has {
			t.Errorf("from.DomainStates still contains equip-go.svnmns.com: %+v", from.DomainStates.V)
		}
	})

	t.Run("Back keeps default_subdomain=true when returning hosts were claimed elsewhere", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equipping.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/health"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com"]', default_subdomain = 0 WHERE id IN (1, 2)`)
		w.load(t)

		if _, err := w.h.Forward(ctx, w.copy, w.to); err != nil {
			t.Fatalf("Forward = %v", err)
		}
		w.db.Write.Exec(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES (3, 'blog', 'web', '["web"]', '["equipping.com"]', '/up', 80)`)
		postState, _ := json.Marshal([]map[string]any{
			service("equip-go-web", []string{"equip-go.houston-copy.invalid"}, oldTarget, "/up"),
			service("equip-web", []string{"equipping.com"}, newTarget, "/health"),
		})
		postDocker := &dockercmdtest.Fake{}
		postDocker.On(dockercmdtest.OK(string(postState)), "exec", "kamal-proxy", "cat")
		w.h.Docker = postDocker
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go' WHERE id = 1`)
		w.load(t)

		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatalf("Back = %v", err)
		}
		from, _ := models.New(w.db.Read).ProjectByID(ctx, 1)
		if !from.DefaultSubdomain || len(from.Hostnames("svnmns.com")) == 0 {
			t.Errorf("Back left source with zero hostnames: default=%v domains=%v", from.DefaultSubdomain, from.Domains.V)
		}
	})

	t.Run("Back keeps default_subdomain=true when source had it enabled before handover", func(t *testing.T) {
		w := setUp(t, both(), false)
		if _, err := w.h.Forward(ctx, w.copy, w.to); err != nil {
			t.Fatalf("Forward = %v", err)
		}
		postState, _ := json.Marshal([]map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/health"),
		})
		postDocker := &dockercmdtest.Fake{}
		postDocker.On(dockercmdtest.OK(string(postState)), "exec", "kamal-proxy", "cat")
		w.h.Docker = postDocker
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go' WHERE id = 1`)
		w.load(t)

		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatalf("Back = %v", err)
		}
		from, _ := models.New(w.db.Read).ProjectByID(ctx, 1)
		if !from.DefaultSubdomain {
			t.Errorf("Back turned off originally-enabled default_subdomain")
		}
	})

	t.Run("Back keeps default_subdomain=true when source redeployed and now routes its default host", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equipping.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.houston-copy.invalid"}, newTarget, "/health"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com"]', default_subdomain = 0 WHERE id IN (1, 2)`)
		w.load(t)

		if _, err := w.h.Forward(ctx, w.copy, w.to); err != nil {
			t.Fatalf("Forward = %v", err)
		}
		postState, _ := json.Marshal([]map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equipping.com"}, newTarget, "/health"),
		})
		postDocker := &dockercmdtest.Fake{}
		postDocker.On(dockercmdtest.OK(string(postState)), "exec", "kamal-proxy", "cat")
		w.h.Docker = postDocker
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go' WHERE id = 1`)
		w.load(t)

		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatalf("Back = %v", err)
		}
		from, _ := models.New(w.db.Read).ProjectByID(ctx, 1)
		if !from.DefaultSubdomain {
			t.Errorf("Back turned off default_subdomain even though equip-go.svnmns.com is actively routed in kamal-proxy")
		}
	})
}

func runCopyDeletion(t *testing.T, w *world, deletionID int64) models.ProjectDeletion {
	t.Helper()
	reg := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			io.WriteString(rw, `{"tags":[]}`)
		default:
			rw.WriteHeader(202)
		}
	}))
	t.Cleanup(reg.Close)

	d := &dockercmdtest.Fake{}
	d.On(dockercmdtest.OK("27.3.1\n"), "version")
	d.On(dockercmdtest.OK("reg1\n"), "ps", "-q", "--filter", "label=com.docker.compose.project=houston")
	d.On(dockercmdtest.OK(`["REGISTRY_STORAGE_DELETE_ENABLED=true"]`), "inspect", "--format", "{{json .Config.Env}}")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := removal.Removal{
		DB:         w.db,
		Docker:     d,
		Registry:   registry.Registry{URL: reg.URL, ComposeProject: "houston", Docker: d},
		Cloudflare: w.cf.URL,
		Services:   dns.Services{MissionControl: "http://mc:8080", Apps: "http://kamal-proxy:80"},
		Backups:    backup.Runner{DB: w.db, Docker: d, Tools: "tools:1", ToolsBin: "/app", Log: log},
		Snapshots:  &backup.Snapshots{Docker: d},
		Tools:      "tools:1",
		KamalHome:  "/home/houston/.kamal",
		RunnersDir: "/var/lib/houston/runners",
		Log:        log,
	}
	if err := r.Do(context.Background(), deletionID, nil); err != nil {
		t.Fatalf("removal.Do: %v", err)
	}
	row, err := models.New(w.db.Read).DeletionByID(context.Background(), deletionID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != "go" {
		t.Fatalf("deletion = %s %q\n%s", row.Status, row.Error, row.Log)
	}
	return row
}

func recordByName(records []cloudflare.Record) map[string]cloudflare.Record {
	out := make(map[string]cloudflare.Record, len(records))
	for _, r := range records {
		out[r.Name] = r
	}
	return out
}

func TestCopyDeletionPreservesOtherProjectRecords(t *testing.T) {
	ctx := context.Background()

	t.Run("failed handover DNS rollback then copy deletion keeps source record and repairs owner", func(t *testing.T) {
		w := setUp(t, both(), false)
		for _, z := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(z)[0]
			if err := w.cf.Client().Patch(ctx, "/zones/"+z+"/dns_records/"+rec.ID, map[string]any{"content": "tun.cfargotunnel.com", "proxied": true}, nil); err != nil {
				t.Fatal(err)
			}
		}
		w.cf.Record("zbase", cloudflare.Record{
			Name:    "copy-only.svnmns.com",
			Type:    "CNAME",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:equip",
		})
		proxy := timeoutAfterPatchProxy(t, w.cf.URL, "/zones/zeq/dns_records/rec2", true)
		w.h.Cloudflare = proxy.URL

		_, err := w.h.Forward(ctx, w.copy, w.to)
		var failed handover.Failed
		if !errors.As(err, &failed) || !strings.Contains(err.Error(), "rollback failed") {
			t.Fatalf("Forward = %v, want Failed with rollback failed", err)
		}
		if got := recordByName(w.cf.Records("zeq"))["equipping.com"].Comment; got != "managed-by:houston project:equip" {
			t.Fatalf("equipping.com comment before cleanup = %q, want stale project:equip", got)
		}

		var deletion models.ProjectDeletion
		if err := w.db.Tx(ctx, func(tx *db.Tx) (err error) {
			deletion, err = models.RequestDeletion(ctx, tx, w.to, w.to.Name, true, "Houston (copy failed)", time.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		runCopyDeletion(t, w, deletion.ID)

		zeq := recordByName(w.cf.Records("zeq"))
		rec, ok := zeq["equipping.com"]
		if !ok {
			t.Fatalf("copy deletion deleted live equipping.com record: %+v", w.cf.Records("zeq"))
		}
		if rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equipping.com comment after copy deletion = %q, want managed-by:houston project:equip-go", rec.Comment)
		}
		zbase := recordByName(w.cf.Records("zbase"))
		if baseRec, ok := zbase["equip.svnmns.com"]; !ok || baseRec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equip.svnmns.com after copy deletion = %+v (ok=%v)", baseRec, ok)
		}
		if _, leaked := zbase["copy-only.svnmns.com"]; leaked {
			t.Errorf("copy-only.svnmns.com was not deleted: %+v", zbase)
		}
	})

	t.Run("Undo with source auto-config off then copy deletion keeps returned records and repairs owner", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com", "copy-only.equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '[]', cloudflare_auto_config = 0 WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com","copy-only.equipping.com"]', cloudflare_auto_config = 1 WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
		for _, z := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(z)[0]
			if err := w.cf.Client().Patch(ctx, "/zones/"+z+"/dns_records/"+rec.ID, map[string]any{
				"content": "tun.cfargotunnel.com",
				"proxied": true,
				"comment": "managed-by:houston project:equip",
			}, nil); err != nil {
				t.Fatal(err)
			}
		}
		w.cf.Record("zbase", cloudflare.Record{
			Name:    "copy-only.svnmns.com",
			Type:    "CNAME",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:equip",
		})
		w.cf.Record("zeq", cloudflare.Record{
			Name:    "copy-only.equipping.com",
			Type:    "CNAME",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:equip",
		})
		w.load(t)

		callsBeforeUndo := len(w.cf.Calls())
		deletion, err := w.h.Undo(ctx, w.copy, "equip", "admin", time.Now())
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if len(w.cf.Calls()) != callsBeforeUndo {
			t.Errorf("Undo called Cloudflare with source auto-config off: %v", w.cf.Calls()[callsBeforeUndo:])
		}
		runCopyDeletion(t, w, deletion.ID)

		zbase := recordByName(w.cf.Records("zbase"))
		if rec, ok := zbase["equip.svnmns.com"]; !ok {
			t.Fatalf("copy deletion deleted returned equip.svnmns.com: %+v", w.cf.Records("zbase"))
		} else if rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equip.svnmns.com comment = %q, want managed-by:houston project:equip-go", rec.Comment)
		}
		if _, leaked := zbase["copy-only.svnmns.com"]; leaked {
			t.Errorf("copy-only.svnmns.com was not deleted: %+v", zbase)
		}

		zeq := recordByName(w.cf.Records("zeq"))
		if rec, ok := zeq["equipping.com"]; !ok {
			t.Fatalf("copy deletion deleted returned equipping.com: %+v", w.cf.Records("zeq"))
		} else if rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equipping.com comment = %q, want managed-by:houston project:equip-go", rec.Comment)
		}
		if _, leaked := zeq["copy-only.equipping.com"]; leaked {
			t.Errorf("copy-only.equipping.com was not deleted: %+v", zeq)
		}
	})

	t.Run("Undo with source auto-config off and no other copy domains in returned zone repairs owner", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '[]', cloudflare_auto_config = 0 WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com"]', cloudflare_auto_config = 1 WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equipping.com"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
		rec := w.cf.Records("zeq")[0]
		if err := w.cf.Client().Patch(ctx, "/zones/zeq/dns_records/"+rec.ID, map[string]any{
			"content": "tun.cfargotunnel.com",
			"proxied": true,
			"comment": "managed-by:houston project:equip",
		}, nil); err != nil {
			t.Fatal(err)
		}
		w.load(t)

		deletion, err := w.h.Undo(ctx, w.copy, "equip", "admin", time.Now())
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		runCopyDeletion(t, w, deletion.ID)

		zeq := recordByName(w.cf.Records("zeq"))
		if rec, ok := zeq["equipping.com"]; !ok {
			t.Fatalf("copy deletion deleted returned equipping.com: %+v", w.cf.Records("zeq"))
		} else if rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equipping.com comment = %q, want managed-by:houston project:equip-go", rec.Comment)
		}
	})

	t.Run("Undo with copy auto-config off and source auto-config on reconciles returned records before copy deletion", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com", "copy-only.equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '[]', cloudflare_auto_config = 1 WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com","copy-only.equipping.com"]', cloudflare_auto_config = 0, domain_states = '{"equipping.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"},"copy-only.equipping.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"}}' WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
		for _, z := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(z)[0]
			if err := w.cf.Client().Patch(ctx, "/zones/"+z+"/dns_records/"+rec.ID, map[string]any{
				"content": "tun.cfargotunnel.com",
				"proxied": true,
				"comment": "managed-by:houston project:equip",
			}, nil); err != nil {
				t.Fatal(err)
			}
		}
		w.cf.Record("zbase", cloudflare.Record{
			Name:    "copy-only.svnmns.com",
			Type:    "CNAME",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:equip",
		})
		w.cf.Record("zeq", cloudflare.Record{
			Name:    "copy-only.equipping.com",
			Type:    "CNAME",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:equip",
		})
		w.load(t)

		deletion, err := w.h.Undo(ctx, w.copy, "equip", "admin", time.Now())
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}

		zbase := recordByName(w.cf.Records("zbase"))
		if rec, ok := zbase["equip.svnmns.com"]; !ok || rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equip.svnmns.com right after Undo = %+v (ok=%v), want project:equip-go", rec, ok)
		}
		if rec, ok := zbase["copy-only.svnmns.com"]; !ok || rec.Comment != "managed-by:houston project:equip" {
			t.Errorf("copy-only.svnmns.com right after Undo = %+v (ok=%v), want preserved project:equip", rec, ok)
		}
		zeq := recordByName(w.cf.Records("zeq"))
		if rec, ok := zeq["equipping.com"]; !ok || rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equipping.com right after Undo = %+v (ok=%v), want project:equip-go", rec, ok)
		}
		if rec, ok := zeq["copy-only.equipping.com"]; !ok || rec.Comment != "managed-by:houston project:equip" {
			t.Errorf("copy-only.equipping.com right after Undo = %+v (ok=%v), want preserved project:equip", rec, ok)
		}
		from, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if st := from.DomainStates.V["equipping.com"]; st.State != "DNS OK" {
			t.Errorf("source domain_states[equipping.com] = %+v, want DNS OK", st)
		}

		runCopyDeletion(t, w, deletion.ID)

		zbase = recordByName(w.cf.Records("zbase"))
		if rec, ok := zbase["equip.svnmns.com"]; !ok || rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equip.svnmns.com after copy deletion = %+v (ok=%v), want project:equip-go", rec, ok)
		}
		if _, ok := zbase["copy-only.svnmns.com"]; !ok {
			t.Errorf("copy-only.svnmns.com was deleted despite copy auto-config off: %+v", zbase)
		}
		zeq = recordByName(w.cf.Records("zeq"))
		if rec, ok := zeq["equipping.com"]; !ok || rec.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equipping.com after copy deletion = %+v (ok=%v), want project:equip-go", rec, ok)
		}
		if _, ok := zeq["copy-only.equipping.com"]; !ok {
			t.Errorf("copy-only.equipping.com was deleted despite copy auto-config off: %+v", zeq)
		}

		d := dns.DNS{Installation: w.h.Installation, API: w.cf.URL}
		if res := d.EnsureDomain(ctx, from, "equipping.com"); res.State.State != "DNS OK" {
			t.Errorf("EnsureDomain on source after copy deletion = %+v, want DNS OK", res.State)
		}
	})

	t.Run("Undo with copy auto-config off skips missing record creation, preserves foreign records, and keeps domain states truthful", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "wildcard-sub.svnmns.com", "equipping.com", "already.equipping.com", "drifted-moved.equipping.com", "drifted-owned.equipping.com", "missing.equipping.com", "other.equipping.com", "unmanaged.nozone.org"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '[]', cloudflare_auto_config = 1 WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["wildcard-sub.svnmns.com","equipping.com","already.equipping.com","drifted-moved.equipping.com","drifted-owned.equipping.com","missing.equipping.com","other.equipping.com","unmanaged.nozone.org"]', cloudflare_auto_config = 0, domain_states = '{"wildcard-sub.svnmns.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"},"equipping.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"},"already.equipping.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"},"drifted-moved.equipping.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"},"drifted-owned.equipping.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"},"missing.equipping.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"},"other.equipping.com":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"},"unmanaged.nozone.org":{"state":"MANUAL","reason":"Cloudflare auto-config is off; manage DNS yourself"}}' WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["wildcard-sub.svnmns.com","equipping.com","already.equipping.com","drifted-moved.equipping.com","drifted-owned.equipping.com","missing.equipping.com","other.equipping.com","unmanaged.nozone.org"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
		rec := w.cf.Records("zeq")[0]
		if err := w.cf.Client().Patch(ctx, "/zones/zeq/dns_records/"+rec.ID, map[string]any{
			"content": "tun.cfargotunnel.com",
			"proxied": true,
			"comment": "managed-by:houston project:equip",
		}, nil); err != nil {
			t.Fatal(err)
		}
		w.cf.Record("zeq", cloudflare.Record{
			Name:    "already.equipping.com",
			Type:    "CNAME",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:equip-go",
		})
		w.cf.Record("zeq", cloudflare.Record{
			Name:    "drifted-moved.equipping.com",
			Type:    "CNAME",
			Content: "other.example.net",
			Proxied: true,
			Comment: "managed-by:houston project:equip",
		})
		w.cf.Record("zeq", cloudflare.Record{
			Name:    "drifted-owned.equipping.com",
			Type:    "CNAME",
			Content: "tun.cfargotunnel.com",
			Proxied: false,
			Comment: "managed-by:houston project:equip-go",
		})
		w.cf.Record("zeq", cloudflare.Record{
			Name:    "other.equipping.com",
			Type:    "CNAME",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:other",
		})
		w.load(t)
		callsBefore := len(w.cf.Calls())

		if _, err := w.h.Undo(ctx, w.copy, "equip", "admin", time.Now()); err != nil {
			t.Fatalf("Undo: %v", err)
		}

		for _, call := range w.cf.Calls()[callsBefore:] {
			if strings.HasPrefix(call, "POST ") || strings.HasPrefix(call, "DELETE ") {
				t.Errorf("Undo created or deleted a Cloudflare record with copy auto-config off: %s", call)
			}
		}
		zeq := recordByName(w.cf.Records("zeq"))
		if r, ok := zeq["equipping.com"]; !ok || r.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("equipping.com = %+v (ok=%v), want project:equip-go", r, ok)
		}
		if r, ok := zeq["already.equipping.com"]; !ok || r.Comment != "managed-by:houston project:equip-go" {
			t.Errorf("already.equipping.com = %+v (ok=%v), want project:equip-go", r, ok)
		}
		if r, ok := zeq["drifted-moved.equipping.com"]; !ok || r.Comment != "managed-by:houston project:equip-go" || r.Content != "other.example.net" {
			t.Errorf("drifted-moved.equipping.com = %+v (ok=%v), want comment moved and content preserved", r, ok)
		}
		if r, ok := zeq["drifted-owned.equipping.com"]; !ok || r.Comment != "managed-by:houston project:equip-go" || r.Proxied {
			t.Errorf("drifted-owned.equipping.com = %+v (ok=%v), want preserved unproxied record", r, ok)
		}
		if _, created := zeq["missing.equipping.com"]; created {
			t.Errorf("Undo created missing.equipping.com despite copy auto-config off: %+v", zeq)
		}
		if r, ok := zeq["other.equipping.com"]; !ok || r.Comment != "managed-by:houston project:other" {
			t.Errorf("other.equipping.com = %+v (ok=%v), want preserved project:other", r, ok)
		}
		if _, created := recordByName(w.cf.Records("zbase"))["wildcard-sub.svnmns.com"]; created {
			t.Errorf("Undo created wildcard-sub.svnmns.com: %+v", w.cf.Records("zbase"))
		}

		from, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if st := from.DomainStates.V["equipping.com"]; st.State != "DNS OK" {
			t.Errorf("equipping.com state = %+v, want DNS OK", st)
		}
		if st := from.DomainStates.V["already.equipping.com"]; st.State != "DNS OK" {
			t.Errorf("already.equipping.com state = %+v, want DNS OK", st)
		}
		if st := from.DomainStates.V["drifted-moved.equipping.com"]; st.State != "MANUAL" || !strings.Contains(st.Reason, "tunnel") {
			t.Errorf("drifted-moved.equipping.com state = %+v, want MANUAL mentioning tunnel", st)
		}
		if st := from.DomainStates.V["drifted-owned.equipping.com"]; st.State != "MANUAL" || !strings.Contains(st.Reason, "tunnel") {
			t.Errorf("drifted-owned.equipping.com state = %+v, want MANUAL mentioning tunnel", st)
		}
		if st := from.DomainStates.V["wildcard-sub.svnmns.com"]; st.State != "WILDCARD" {
			t.Errorf("wildcard-sub.svnmns.com state = %+v, want WILDCARD", st)
		}
		if st := from.DomainStates.V["missing.equipping.com"]; st.State != "MANUAL" || strings.Contains(st.Reason, "manage DNS yourself") {
			t.Errorf("missing.equipping.com state = %+v, want truthful MANUAL state", st)
		}
		if st := from.DomainStates.V["other.equipping.com"]; st.State != "MANUAL" || strings.Contains(st.Reason, "manage DNS yourself") {
			t.Errorf("other.equipping.com state = %+v, want truthful MANUAL state", st)
		}
		if st := from.DomainStates.V["unmanaged.nozone.org"]; st.State != "ZONE NOT IN CLOUDFLARE YET" || !strings.Contains(st.Reason, "Add nozone.org to Cloudflare") {
			t.Errorf("unmanaged.nozone.org state = %+v, want ZONE NOT IN CLOUDFLARE YET mentioning nozone.org", st)
		}
	})

	t.Run("Undo with copy auto-config off rolls back rewritten comment when a later host fails", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET domains = '[]', cloudflare_auto_config = 1 WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com"]', cloudflare_auto_config = 0 WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
		for _, z := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(z)[0]
			if err := w.cf.Client().Patch(ctx, "/zones/"+z+"/dns_records/"+rec.ID, map[string]string{"comment": "managed-by:houston project:equip"}, nil); err != nil {
				t.Fatal(err)
			}
		}
		w.load(t)
		callsBefore := len(w.cf.Calls())
		w.cf.FailCall("PATCH /zones/zeq/dns_records/rec2", "temporary outage")

		_, err := w.h.Undo(ctx, w.copy, "equip", "admin", time.Now())
		var refused models.Refused
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), "temporary outage") {
			t.Fatalf("Undo = %v, want Refused mentioning temporary outage", err)
		}
		var zbasePatches int
		for _, call := range w.cf.Calls()[callsBefore:] {
			if call == "PATCH /zones/zbase/dns_records/rec1" {
				zbasePatches++
			}
		}
		if zbasePatches != 2 {
			t.Errorf("zbase PATCH count = %d, want 2 (forward + rollback); calls=%v", zbasePatches, w.cf.Calls()[callsBefore:])
		}
		if got := w.comment("zbase"); got != "managed-by:houston project:equip" {
			t.Errorf("zbase comment after rollback = %q, want managed-by:houston project:equip", got)
		}
		if got := w.comment("zeq"); got != "managed-by:houston project:equip" {
			t.Errorf("zeq comment after rollback = %q, want managed-by:houston project:equip", got)
		}
		if len(w.scripts()) != 2 {
			t.Errorf("kamal-proxy not rolled back: scripts=%q", w.scripts())
		}
	})

	t.Run("Undo with copy auto-config off rolls back rewritten comments when maintenance routes push fails", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.h.Services = dns.Services{MissionControl: "http://mc:8080", Apps: "http://proxy:80"}
		w.db.Write.Exec(`UPDATE projects SET domains = '[]', cloudflare_auto_config = 1, maintenance_since = CURRENT_TIMESTAMP WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com"]', cloudflare_auto_config = 0 WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip.svnmns.com","equipping.com"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
		for _, z := range []string{"zbase", "zeq"} {
			rec := w.cf.Records(z)[0]
			if err := w.cf.Client().Patch(ctx, "/zones/"+z+"/dns_records/"+rec.ID, map[string]string{"comment": "managed-by:houston project:equip"}, nil); err != nil {
				t.Fatal(err)
			}
		}
		w.load(t)
		callsBefore := len(w.cf.Calls())
		w.cf.FailCall("PUT /accounts/acct/cfd_tunnel/tun/configurations", "tunnel down")

		_, err := w.h.Undo(ctx, w.copy, "equip", "admin", time.Now())
		var refused models.Refused
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), "maintenance routes") {
			t.Fatalf("Undo = %v, want Refused mentioning maintenance routes", err)
		}
		var zbasePatches, zeqPatches int
		for _, call := range w.cf.Calls()[callsBefore:] {
			if call == "PATCH /zones/zbase/dns_records/rec1" {
				zbasePatches++
			}
			if call == "PATCH /zones/zeq/dns_records/rec2" {
				zeqPatches++
			}
		}
		if zbasePatches != 2 || zeqPatches != 2 {
			t.Errorf("PATCH counts = zbase:%d zeq:%d, want 2 each (forward + rollback); calls=%v", zbasePatches, zeqPatches, w.cf.Calls()[callsBefore:])
		}
		if got := w.comment("zbase"); got != "managed-by:houston project:equip" {
			t.Errorf("zbase comment after rollback = %q, want managed-by:houston project:equip", got)
		}
		if got := w.comment("zeq"); got != "managed-by:houston project:equip" {
			t.Errorf("zeq comment after rollback = %q, want managed-by:houston project:equip", got)
		}
		from, _ := models.New(w.db.Read).ProjectByID(ctx, 1)
		if len(from.Domains.V) != 0 {
			t.Errorf("source domains not rolled back: %v", from.Domains.V)
		}
		if len(w.scripts()) != 2 {
			t.Errorf("kamal-proxy not rolled back: scripts=%q", w.scripts())
		}
	})
}

func TestForwardWaitsBrieflyForSourceDeploy(t *testing.T) {
	ctx := context.Background()
	w := setUp(t, both(), false)
	w.h.LeaseRetryEvery = 25 * time.Millisecond
	if _, err := w.db.Write.Exec(`INSERT INTO deploys (id, project_id, number, kind, status, sha, ref, heartbeat_at) VALUES (30, 1, 3, 'deploy', 'in_flight', 'aaa', 'main', CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, _ = w.db.Write.Exec(`UPDATE deploys SET status = 'hold', proposed_name = 'equip' WHERE id = 30`)
	}()

	moved, err := w.h.Forward(ctx, w.copy, w.to)
	if err != nil || !slices.Equal(moved, []string{"equip.svnmns.com", "equipping.com"}) {
		t.Fatalf("Forward while brief source deploy in flight = %v, %v", moved, err)
	}
}

func TestBackContinuesWhenReturnedDomainZoneNotInCloudflare(t *testing.T) {
	ctx := context.Background()
	w := setUp(t, []map[string]any{
		service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
		service("equip-web", []string{"equip.svnmns.com", "equipping.com", "unmanaged.missing.org"}, newTarget, "/up"),
	}, false)
	w.db.Write.Exec(`UPDATE projects SET domains = '[]' WHERE id = 1`)
	w.db.Write.Exec(`UPDATE projects SET domains = '["equipping.com","unmanaged.missing.org"]' WHERE id = 2`)
	w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equipping.com","unmanaged.missing.org"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
	rec := w.cf.Records("zeq")[0]
	if err := w.cf.Client().Patch(ctx, "/zones/zeq/dns_records/"+rec.ID, map[string]string{"comment": "managed-by:houston project:equip"}, nil); err != nil {
		t.Fatal(err)
	}
	w.load(t)

	if err := w.h.Back(ctx, w.copy); err != nil {
		t.Fatalf("Back refused when returned domain's zone isn't in Cloudflare: %v", err)
	}
	if w.comment("zeq") != "managed-by:houston project:equip-go" {
		t.Errorf("equipping.com comment = %q, want managed-by:houston project:equip-go", w.comment("zeq"))
	}
	from, err := models.New(w.db.Read).ProjectByID(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(from.Domains.V, "equipping.com") || !slices.Contains(from.Domains.V, "unmanaged.missing.org") {
		t.Errorf("from.Domains = %v, want equipping.com and unmanaged.missing.org", from.Domains.V)
	}
	if st := from.DomainStates.V["unmanaged.missing.org"]; st.State != "ZONE NOT IN CLOUDFLARE YET" {
		t.Errorf("from.DomainStates[unmanaged.missing.org] = %+v, want ZONE NOT IN CLOUDFLARE YET", st)
	}
}

func TestBackRefusesActiveChildCopy(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{"queued", "running"} {
		t.Run("child copy "+status, func(t *testing.T) {
			w := setUp(t, []map[string]any{
				service("equip-go-web", []string{"equip-go.svnmns.com"}, oldTarget, "/up"),
				service("equip-web", []string{"equip.svnmns.com", "equipping.com"}, newTarget, "/up"),
			}, false)
			w.db.Write.Exec(`UPDATE projects SET domains = '[]' WHERE id = 1`)
			w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equipping.com"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
			w.db.Write.Exec(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES (3, 'mart', 'web', '["web"]', '["equipping.com"]', '/up', 80)`)
			w.db.Write.Exec(`INSERT INTO project_copies (id, project_id, from_project_id, from_name, to_name, sha, requested_by, status) VALUES (2, 3, 2, 'equip', 'mart', 'bbb', 'admin', ?)`, status)
			w.load(t)

			err := w.h.Back(ctx, w.copy)
			var failed handover.Failed
			if !errors.As(err, &failed) || !strings.Contains(err.Error(), "mart") {
				t.Fatalf("Back while child copy %s = %v, want Failed mentioning mart", status, err)
			}
			if len(w.scripts()) != 0 || len(w.cf.Calls()) != 0 {
				t.Errorf("Back touched proxy or Cloudflare while child copy active: scripts=%v cf=%v", w.scripts(), w.cf.Calls())
			}

			owners, err := models.HostOwners(ctx, models.New(w.db.Read), "svnmns.com")
			if err != nil {
				t.Fatal(err)
			}
			if owners["mart.svnmns.com"] != "mart" {
				t.Errorf("HostOwners[mart.svnmns.com] = %q, want mart (pending copy still counted)", owners["mart.svnmns.com"])
			}
		})
	}
}

func TestUndoChainedCopyWithFailedChildCopy(t *testing.T) {
	ctx := context.Background()

	setupChained := func(t *testing.T, sourceAutoConfig int) *world {
		t.Helper()
		w := setUp(t, []map[string]any{
			service("shop-web", []string{"shop.svnmns.com"}, oldTarget, "/up"),
			service("store-web", []string{"store.svnmns.com", "equipping.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE projects SET name = 'shop', domains = '[]', cloudflare_auto_config = ? WHERE id = 1`, sourceAutoConfig)
		w.db.Write.Exec(`UPDATE projects SET name = 'store', domains = '["equipping.com"]', cloudflare_auto_config = 1 WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET from_name = 'shop', to_name = 'store', status = 'go', handed_over = '["equipping.com"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
		w.db.Write.Exec(`INSERT INTO projects (id, name, app_service, services, domains, health, port) VALUES (3, 'mart', 'web', '["web"]', '["equipping.com"]', '/up', 80)`)
		w.db.Write.Exec(`INSERT INTO project_copies (id, project_id, from_project_id, from_name, to_name, sha, requested_by, status, error) VALUES (2, 3, 2, 'store', 'mart', 'bbb', 'admin', 'no_go', 'build failed')`)
		rec := w.cf.Records("zeq")[0]
		if err := w.cf.Client().Patch(ctx, "/zones/zeq/dns_records/"+rec.ID, map[string]any{
			"content": "tun.cfargotunnel.com",
			"proxied": true,
			"comment": "managed-by:houston project:store",
		}, nil); err != nil {
			t.Fatal(err)
		}
		w.load(t)
		return w
	}

	t.Run("auto-config on returns domain to shop despite leftover failed mart", func(t *testing.T) {
		w := setupChained(t, 1)

		deletion, err := w.h.Undo(ctx, w.copy, "store", "admin", time.Now())
		if err != nil {
			t.Fatalf("Undo with failed child copy = %v", err)
		}
		if len(w.scripts()) != 1 || !strings.Contains(w.scripts()[0], "kamal-proxy deploy shop-web --target "+oldTarget+" --host shop.svnmns.com --host equipping.com ") {
			t.Fatalf("kamal-proxy scripts = %q, want equipping.com returned to shop-web", w.scripts())
		}
		shop, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(shop.Domains.V, "equipping.com") {
			t.Errorf("shop.Domains = %v, want equipping.com", shop.Domains.V)
		}
		if got := recordByName(w.cf.Records("zeq"))["equipping.com"].Comment; got != "managed-by:houston project:shop" {
			t.Errorf("equipping.com comment after Undo = %q, want managed-by:houston project:shop", got)
		}
		runCopyDeletion(t, w, deletion.ID)
		if rec, ok := recordByName(w.cf.Records("zeq"))["equipping.com"]; !ok || rec.Comment != "managed-by:houston project:shop" {
			t.Errorf("equipping.com after store deletion = %+v (ok=%v)", rec, ok)
		}
	})

	t.Run("source auto-config off repairs owner to shop rather than alphabetically earlier failed mart", func(t *testing.T) {
		w := setupChained(t, 0)

		deletion, err := w.h.Undo(ctx, w.copy, "store", "admin", time.Now())
		if err != nil {
			t.Fatalf("Undo with failed child copy = %v", err)
		}
		shop, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(shop.Domains.V, "equipping.com") {
			t.Fatalf("shop.Domains = %v, want equipping.com", shop.Domains.V)
		}
		runCopyDeletion(t, w, deletion.ID)
		if rec, ok := recordByName(w.cf.Records("zeq"))["equipping.com"]; !ok || rec.Comment != "managed-by:houston project:shop" {
			t.Errorf("equipping.com after store deletion = %+v (ok=%v), want managed-by:houston project:shop", rec, ok)
		}
	})
}

func TestBackReturnsSourceOwnDefaultSubdomain(t *testing.T) {
	ctx := context.Background()

	t.Run("re-enables default_subdomain without duplicating custom domains and clears stale state when DNS is OK", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"keep.equipping.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equip-go.svnmns.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE installations SET dns_mode = 'per_host' WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["keep.equipping.com"]', default_subdomain = 0, cloudflare_auto_config = 1, domain_states = '{"equip-go.svnmns.com":{"state":"MANUAL","reason":"stale"}}' WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equip-go.svnmns.com"]', default_subdomain = 1, cloudflare_auto_config = 1 WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip-go.svnmns.com"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
		w.cf.Record("zbase", cloudflare.Record{
			Name:    "equip-go.svnmns.com",
			Type:    "CNAME",
			Content: "tun.cfargotunnel.com",
			Proxied: true,
			Comment: "managed-by:houston project:equip",
		})
		inst, _ := models.New(w.db.Read).CurrentInstallation(ctx)
		w.h.Installation = inst
		w.load(t)

		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatalf("Back: %v", err)
		}
		from, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if !from.DefaultSubdomain {
			t.Errorf("from.DefaultSubdomain = false, want true")
		}
		if !slices.Equal(from.Domains.V, []string{"keep.equipping.com"}) {
			t.Errorf("from.Domains = %v, want [keep.equipping.com]", from.Domains.V)
		}
		if _, has := from.DomainStates.V["equip-go.svnmns.com"]; has {
			t.Errorf("from.DomainStates still has equip-go.svnmns.com: %+v", from.DomainStates.V)
		}
		if got := recordByName(w.cf.Records("zbase"))["equip-go.svnmns.com"].Comment; got != "managed-by:houston project:equip-go" {
			t.Errorf("equip-go.svnmns.com comment = %q, want managed-by:houston project:equip-go", got)
		}
	})

	t.Run("records non-OK state on returned default host in per_host mode when copy had auto-config off", func(t *testing.T) {
		w := setUp(t, []map[string]any{
			service("equip-go-web", []string{"keep.equipping.com"}, oldTarget, "/up"),
			service("equip-web", []string{"equip.svnmns.com", "equip-go.svnmns.com"}, newTarget, "/up"),
		}, false)
		w.db.Write.Exec(`UPDATE installations SET dns_mode = 'per_host' WHERE id = 1`)
		w.db.Write.Exec(`INSERT INTO deploys (project_id, number, status, sha, ref, heartbeat_at) VALUES (1, 1, 'go', 'aaa', 'main', CURRENT_TIMESTAMP)`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["keep.equipping.com"]', default_subdomain = 0, cloudflare_auto_config = 1 WHERE id = 1`)
		w.db.Write.Exec(`UPDATE projects SET domains = '["equip-go.svnmns.com"]', default_subdomain = 1, cloudflare_auto_config = 0 WHERE id = 2`)
		w.db.Write.Exec(`UPDATE project_copies SET status = 'go', handed_over = '["equip-go.svnmns.com"]', handed_over_at = CURRENT_TIMESTAMP WHERE id = 1`)
		inst, _ := models.New(w.db.Read).CurrentInstallation(ctx)
		w.h.Installation = inst
		w.load(t)

		if err := w.h.Back(ctx, w.copy); err != nil {
			t.Fatalf("Back: %v", err)
		}
		from, err := models.New(w.db.Read).ProjectByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if !from.DefaultSubdomain || !slices.Equal(from.Domains.V, []string{"keep.equipping.com"}) {
			t.Errorf("from after Back = default:%v domains:%v", from.DefaultSubdomain, from.Domains.V)
		}
		if st := from.DomainStates.V["equip-go.svnmns.com"]; st.State != "MANUAL" {
			t.Errorf("from.DomainStates[equip-go.svnmns.com] = %+v, want MANUAL", st)
		}
		mgr := domains.Manager{DB: w.db, Docker: w.docker, Cloudflare: w.cf.URL}
		sum, err := mgr.Summary(ctx, inst, from)
		if err != nil {
			t.Fatal(err)
		}
		if len(sum.Domains) == 0 || sum.Domains[0].Host != "equip-go.svnmns.com" || sum.Domains[0].State != "MANUAL" {
			t.Errorf("Summary domains = %+v, want equip-go.svnmns.com MANUAL", sum.Domains)
		}
	})
}
