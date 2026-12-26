package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/gantry/crypt"
	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/ws"
	"golang.org/x/crypto/bcrypt"

	"github.com/scttymn/houston/mission_control/config"
	"github.com/scttymn/houston/mission_control/db/migrations"
)

func TestTaskReadsEncrypted(t *testing.T) {
	ctx := context.Background()
	key := crypt.NewKey()
	cfg := config.Load(func(k string) string {
		return map[string]string{"GANTRY_ENV": "test", "ENCRYPTION_KEYS": key, "DATABASE_URL": "sqlite://" + filepath.Join(t.TempDir(), "mc.sqlite3")}[k]
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var out, errOut bytes.Buffer
	if code := command(ctx, cfg, logger, []string{"task", "port"}, nil, &out, &errOut); code != 0 || out.String() != "open\n" {
		t.Fatalf("before setup: %d %q %q", code, out.String(), errOut.String())
	}
	keys, _ := crypt.ParseKeys(key)
	crypt.Use(keys...)
	d, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Write.Exec(`INSERT INTO installations (id, port_open, cloudflare_api_token) VALUES (1, FALSE, ?)`, crypt.Of("cf-token")); err != nil {
		t.Fatal(err)
	}
	d.Close()
	crypt.Use()
	out.Reset()
	if code := command(ctx, cfg, logger, []string{"task", "port"}, nil, &out, &errOut); code != 0 || out.String() != "closed\n" {
		t.Errorf("with a saved token: %d %q %q", code, out.String(), errOut.String())
	}
}

func TestServeClosesResourceWebSocket(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Cleanup(func() { crypt.Use() })
	key := crypt.NewKey()
	dbURL := "sqlite://" + filepath.Join(t.TempDir(), "mc.sqlite3")
	d, err := db.Open(context.Background(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrations.Up(context.Background(), d); err != nil {
		d.Close()
		t.Fatal(err)
	}
	digest, err := bcrypt.GenerateFromPassword([]byte("correct horse battery"), bcrypt.MinCost)
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	if _, err := d.Write.Exec(`INSERT INTO users (email_address, password_digest) VALUES ('one@example.com', ?)`, string(digest)); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if _, err := d.Write.Exec(`INSERT INTO projects (name, app_service, services, domains, domain_states, volumes, health, port, backup_schedule, details) VALUES ('shop', 'web', '["web"]', '[]', '{}', '[]', '/', 80, 'daily 03:00', '{}')`); err != nil {
		d.Close()
		t.Fatal(err)
	}
	d.Close()

	cfg := config.Load(func(k string) string {
		return map[string]string{
			"GANTRY_ENV":      "test",
			"ADDR":            "127.0.0.1:0",
			"JOBS_IN_SERVER":  "false",
			"SECRET_KEY":      "test-signing-key-0123456789abcdef",
			"ENCRYPTION_KEYS": key,
			"DATABASE_URL":    dbURL,
		}[k]
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	serveCtx, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()
	listening := make(chan string, 1)
	serveErr := make(chan error, 1)
	go func() { serveErr <- serve(serveCtx, cfg, logger, listening) }()

	var addr string
	select {
	case addr = <-listening:
	case err := <-serveErr:
		t.Fatalf("serve exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server to listen")
	}

	form := url.Values{"email_address": {"one@example.com"}, "password": {"correct horse battery"}}
	req, err := http.NewRequest("POST", "http://"+addr+"/sign-in", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("sign-in = %d, want 302", resp.StatusCode)
	}
	var cookies []string
	for _, c := range resp.Cookies() {
		cookies = append(cookies, c.Name+"="+c.Value)
	}
	if len(cookies) == 0 {
		t.Fatal("sign-in returned no session cookie")
	}

	dialCtx, cancelDial := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDial()
	conn, err := ws.Dial(dialCtx, "ws://"+addr+"/ws/resources", &ws.DialOptions{
		HTTPHeader: http.Header{
			"Origin": {"http://" + addr},
			"Cookie": {strings.Join(cookies, "; ")},
		},
	})
	if err != nil {
		t.Fatalf("ws.Dial = %v", err)
	}
	defer conn.CloseNow()

	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFirst()
	op, msg, err := conn.Read(firstCtx)
	if err != nil || op != ws.OpText || !strings.Contains(string(msg), `<turbo-stream action="update" targets="[data-resources=&#39;shop&#39;]">`) {
		t.Fatalf("first frame = (%v, %q, %v)", op, string(msg), err)
	}

	cancelServe()

	readCtx, cancelRead := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRead()
	op, _, err = conn.Read(readCtx)
	if !errors.Is(err, io.EOF) || op != ws.OpClose {
		t.Errorf("ws read after shutdown = (%v, %v), want (OpClose, io.EOF)", op, err)
	}

	select {
	case err := <-serveErr:
		if err != nil {
			t.Errorf("serve returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down cleanly")
	}
}
