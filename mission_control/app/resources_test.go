package app_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scttymn/gantry/ws"

	"github.com/scttymn/houston/mission_control/app"
	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/projects"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
)

type resourceDockerFake struct {
	mu      sync.Mutex
	stats   string
	inspect string
	df      string
	info    string
	calls   int
	onStats func(ctx context.Context) dockercmd.Result
}

func newResourceDockerFake() *resourceDockerFake {
	return &resourceDockerFake{
		stats:   `{"ID":"w1","Name":"shop-web-` + strings.Repeat("a", 12) + `","CPUPerc":"12.50%","MemUsage":"300MiB / 1GiB"}`,
		inspect: "w1 0 0",
		df:      "[]",
		info:    "4 8589934592",
	}
}

func (f *resourceDockerFake) Run(ctx context.Context, args []string, o dockercmd.Opts) dockercmd.Result {
	if len(args) == 0 {
		return dockercmd.Result{OK: true}
	}
	switch args[0] {
	case "stats":
		f.mu.Lock()
		f.calls++
		hook := f.onStats
		out := f.stats
		f.mu.Unlock()
		if hook != nil {
			return hook(ctx)
		}
		return dockercmd.Result{OK: true, Output: out}
	case "inspect":
		f.mu.Lock()
		out := f.inspect
		f.mu.Unlock()
		return dockercmd.Result{OK: true, Output: out}
	case "system":
		f.mu.Lock()
		out := f.df
		f.mu.Unlock()
		return dockercmd.Result{OK: true, Output: out}
	case "info":
		f.mu.Lock()
		out := f.info
		f.mu.Unlock()
		return dockercmd.Result{OK: true, Output: out}
	default:
		return dockercmd.Result{OK: true}
	}
}

func (f *resourceDockerFake) Pipe(ctx context.Context, from, to []string, o dockercmd.Opts) dockercmd.Result {
	return dockercmd.Result{OK: true}
}

func (f *resourceDockerFake) statsCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *resourceDockerFake) setStats(stats, inspect string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stats = stats
	f.inspect = inspect
}

func (f *resourceDockerFake) setOnStats(fn func(ctx context.Context) dockercmd.Result) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onStats = fn
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

type resourceEnv struct {
	t         *testing.T
	app       *app.App
	fake      *resourceDockerFake
	logs      *syncBuffer
	srv       *httptest.Server
	wsURL     string
	origin    string
	cookie    string
	cancelRun context.CancelFunc
	runDone   chan struct{}
}

func newResourceEnv(t *testing.T, interval time.Duration) *resourceEnv {
	t.Helper()
	a, _ := admin(t)
	firstRunDone(t, a)
	must(t, a, `UPDATE installations SET base_domain = 'svnmns.com' WHERE id = 1`)
	must(t, a, `INSERT INTO projects (id, name, app_service, services, domains, domain_states, volumes, health, port, backup_schedule, details) VALUES
		(1, 'shop', 'web', '["web"]', '[]', '{}', '[]', '/', 80, 'daily 03:00', '{}'),
		(2, 'blog', 'web', '["web"]', '[]', '{}', '[]', '/', 80, 'daily 03:00', '{}')`)
	fake := newResourceDockerFake()
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	a.Stats.Docker = fake
	a.Stats.Log = logger
	a.Resources.Log = logger
	a.Resources.Interval = interval

	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)

	form := url.Values{"email_address": {"one@example.com"}, "password": {password}}
	req, err := http.NewRequest("POST", srv.URL+"/sign-in", strings.NewReader(form.Encode()))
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

	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		a.Resources.Run(runCtx)
	}()
	t.Cleanup(func() {
		a.Resources.Close()
		cancelRun()
		<-runDone
	})

	return &resourceEnv{
		t:         t,
		app:       a,
		fake:      fake,
		logs:      logs,
		srv:       srv,
		wsURL:     "ws" + strings.TrimPrefix(srv.URL, "http") + projects.ResourcesPath,
		origin:    srv.URL,
		cookie:    strings.Join(cookies, "; "),
		cancelRun: cancelRun,
		runDone:   runDone,
	}
}

func (e *resourceEnv) dial(origin, cookie string) (*ws.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h := http.Header{}
	if origin != "" {
		h.Set("Origin", origin)
	}
	if cookie != "" {
		h.Set("Cookie", cookie)
	}
	return ws.Dial(ctx, e.wsURL, &ws.DialOptions{HTTPHeader: h})
}

func (e *resourceEnv) mustDial() *ws.Conn {
	e.t.Helper()
	conn, err := e.dial(e.origin, e.cookie)
	if err != nil {
		e.t.Fatalf("ws.Dial = %v", err)
	}
	e.t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func readTextFrame(t *testing.T, conn *ws.Conn, timeout time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	op, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws.Read = %v", err)
	}
	if op != ws.OpText {
		t.Fatalf("ws.Read op = %v, want OpText", op)
	}
	return string(data)
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func (e *resourceEnv) signInNewSession() string {
	e.t.Helper()
	form := url.Values{"email_address": {"one@example.com"}, "password": {password}}
	req, err := http.NewRequest("POST", e.srv.URL+"/sign-in", strings.NewReader(form.Encode()))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		e.t.Fatalf("sign-in = %d, want 302", resp.StatusCode)
	}
	var cookies []string
	for _, c := range resp.Cookies() {
		cookies = append(cookies, c.Name+"="+c.Value)
	}
	if len(cookies) == 0 {
		e.t.Fatal("sign-in returned no session cookie")
	}
	return strings.Join(cookies, "; ")
}

func (e *resourceEnv) signOut(cookie string) {
	e.t.Helper()
	form := url.Values{"_method": {"delete"}}
	req, err := http.NewRequest("POST", e.srv.URL+"/session", strings.NewReader(form.Encode()))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Cookie", cookie)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("sign-out = %d, want 303", resp.StatusCode)
	}
}

func (e *resourceEnv) mustDialWithCookie(cookie string) *ws.Conn {
	e.t.Helper()
	conn, err := e.dial(e.origin, cookie)
	if err != nil {
		e.t.Fatalf("ws.Dial = %v", err)
	}
	e.t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func TestResourcesAuthAndOrigin(t *testing.T) {
	env := newResourceEnv(t, 40*time.Millisecond)

	_, err := env.dial(env.origin, "")
	var dialErr *ws.DialError
	if !errors.As(err, &dialErr) || dialErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated dial = %v, want 401", err)
	}
	if env.fake.statsCalls() != 0 || env.app.Resources.Clients() != 0 {
		t.Errorf("after unauthenticated dial: calls=%d clients=%d", env.fake.statsCalls(), env.app.Resources.Clients())
	}

	_, err = env.dial("https://evil.example", env.cookie)
	dialErr = nil
	if !errors.As(err, &dialErr) || dialErr.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin dial = %v, want 403", err)
	}
	if env.fake.statsCalls() != 0 || env.app.Resources.Clients() != 0 {
		t.Errorf("after cross-origin dial: calls=%d clients=%d", env.fake.statsCalls(), env.app.Resources.Clients())
	}

	dialCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = ws.Dial(dialCtx, env.wsURL, &ws.DialOptions{
		HTTPHeader: http.Header{
			"Origin": {env.origin},
			"Cookie": {env.cookie},
			"Cf-Ray": {"8f-MCI"},
		},
	})
	dialErr = nil
	if !errors.As(err, &dialErr) || dialErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("direct session over tunnel dial = %v, want 401", err)
	}
	if env.fake.statsCalls() != 0 || env.app.Resources.Clients() != 0 {
		t.Errorf("after mismatched-binding dial: calls=%d clients=%d", env.fake.statsCalls(), env.app.Resources.Clients())
	}
}

func TestResourcesExpiredReconnectDoesNotHijackSignIn(t *testing.T) {
	t.Run("no prior return_to", func(t *testing.T) {
		a, b := admin(t)
		firstRunDone(t, a)
		if w := b.do("GET", projects.ResourcesPath, nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("signed-out GET %s = %d, want 401", projects.ResourcesPath, w.Code)
		}
		for _, c := range b.jar {
			if c.Name == "return_to" {
				t.Fatalf("GET %s set return_to cookie: %+v", projects.ResourcesPath, c)
			}
		}
		if w := b.signIn("one@example.com", password); w.Code != http.StatusFound || location(w) != "/" {
			t.Fatalf("sign-in after %s = %d %q, want 302 /", projects.ResourcesPath, w.Code, location(w))
		}
	})

	t.Run("preserves existing return_to", func(t *testing.T) {
		a, b := admin(t)
		firstRunDone(t, a)
		if w := b.do("GET", "/projects/shop", nil); w.Code != http.StatusFound || location(w) != "/sign-in" {
			t.Fatalf("GET /projects/shop = %d %q", w.Code, location(w))
		}
		if w := b.do("GET", projects.ResourcesPath, nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("signed-out GET %s = %d, want 401", projects.ResourcesPath, w.Code)
		}
		if w := b.signIn("one@example.com", password); w.Code != http.StatusFound || location(w) != "/projects/shop" {
			t.Fatalf("sign-in after %s = %d %q, want 302 /projects/shop", projects.ResourcesPath, w.Code, location(w))
		}
	})
}

func TestResourcesWaitsForInFlightAPISample(t *testing.T) {
	env := newResourceEnv(t, 2*time.Second)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	env.fake.setOnStats(func(ctx context.Context) dockercmd.Result {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return dockercmd.Result{
				OK:     true,
				Output: `{"ID":"w1","Name":"shop-web-` + strings.Repeat("a", 12) + `","CPUPerc":"12.50%","MemUsage":"300MiB / 1GiB"}`,
			}
		case <-ctx.Done():
			return dockercmd.Result{Code: dockercmd.TimedOut}
		}
	})

	rawToken := "hou_test_resources_inflight_token"
	must(t, env.app, `INSERT INTO api_tokens (name, token_digest) VALUES ('cli', ?)`, models.Digest(rawToken))

	apiDone := make(chan int, 1)
	go func() {
		req, err := http.NewRequest("GET", env.srv.URL+"/api/v1/projects", nil)
		if err != nil {
			apiDone <- 0
			return
		}
		req.Header.Set("Authorization", "Bearer "+rawToken)
		req.Header.Set("Accept", "application/json")
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			apiDone <- 0
			return
		}
		resp.Body.Close()
		apiDone <- resp.StatusCode
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("API stats sample never started")
	}

	conn := env.mustDial()
	waitUntil(t, 2*time.Second, "client joined", func() bool {
		return env.app.Resources.Clients() == 1
	})
	time.Sleep(40 * time.Millisecond)
	close(release)

	if code := <-apiDone; code != http.StatusOK {
		t.Fatalf("GET /api/v1/projects = %d, want 200", code)
	}

	first := readTextFrame(t, conn, 2*time.Second)
	contains(t, first,
		`<turbo-stream action="update" targets="[data-resources=&#39;shop&#39;]"><template>`,
		`<span class="usage__amount">0.12 cores</span>`,
		`<span class="usage__amount">300 MB</span>`,
	)
	if n := env.fake.statsCalls(); n != 1 {
		t.Errorf("stats calls = %d, want 1", n)
	}
}

func TestResourcesClosesSocketWhenSessionEnds(t *testing.T) {
	t.Run("signed out", func(t *testing.T) {
		env := newResourceEnv(t, 50*time.Millisecond)
		conn := env.mustDial()
		contains(t, readTextFrame(t, conn, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)

		env.signOut(env.cookie)
		env.fake.setStats(
			`{"ID":"w1","Name":"shop-web-`+strings.Repeat("a", 12)+`","CPUPerc":"88.00%","MemUsage":"700MiB / 1GiB"}`,
			"w1 0 0",
		)

		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for {
			op, data, err := conn.Read(readCtx)
			if err != nil {
				if !errors.Is(err, io.EOF) || op != ws.OpClose {
					t.Fatalf("read after sign-out = (%v, %v), want (OpClose, io.EOF)", op, err)
				}
				break
			}
			if strings.Contains(string(data), "0.88 cores") {
				t.Fatalf("signed-out socket received post-sign-out stats: %s", string(data))
			}
		}

		waitUntil(t, 2*time.Second, "0 clients after sign-out", func() bool {
			return env.app.Resources.Clients() == 0
		})
		after := env.fake.statsCalls()
		time.Sleep(150 * time.Millisecond)
		if n := env.fake.statsCalls(); n != after {
			t.Errorf("sampling continued after session ended: %d -> %d", after, n)
		}
	})

	t.Run("idle expired", func(t *testing.T) {
		env := newResourceEnv(t, 50*time.Millisecond)
		conn := env.mustDial()
		contains(t, readTextFrame(t, conn, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)

		must(t, env.app, `UPDATE sessions SET last_seen_at = ?`, time.Now().Add(-15*24*time.Hour))
		env.fake.setStats(
			`{"ID":"w1","Name":"shop-web-`+strings.Repeat("a", 12)+`","CPUPerc":"88.00%","MemUsage":"700MiB / 1GiB"}`,
			"w1 0 0",
		)

		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for {
			op, data, err := conn.Read(readCtx)
			if err != nil {
				if !errors.Is(err, io.EOF) || op != ws.OpClose {
					t.Fatalf("read after idle expiry = (%v, %v), want (OpClose, io.EOF)", op, err)
				}
				break
			}
			if strings.Contains(string(data), "0.88 cores") {
				t.Fatalf("expired socket received post-expiry stats: %s", string(data))
			}
		}
		waitUntil(t, 2*time.Second, "0 clients after idle expiry", func() bool {
			return env.app.Resources.Clients() == 0
		})
	})

	t.Run("lifetime expired", func(t *testing.T) {
		env := newResourceEnv(t, 50*time.Millisecond)
		conn := env.mustDial()
		contains(t, readTextFrame(t, conn, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)

		must(t, env.app, `UPDATE sessions SET created_at = ?`, time.Now().Add(-31*24*time.Hour))

		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for {
			op, _, err := conn.Read(readCtx)
			if err != nil {
				if !errors.Is(err, io.EOF) || op != ws.OpClose {
					t.Fatalf("read after lifetime expiry = (%v, %v), want (OpClose, io.EOF)", op, err)
				}
				break
			}
		}
		waitUntil(t, 2*time.Second, "0 clients after lifetime expiry", func() bool {
			return env.app.Resources.Clients() == 0
		})
	})

	t.Run("keeps valid sibling session open", func(t *testing.T) {
		env := newResourceEnv(t, 50*time.Millisecond)
		cookie2 := env.signInNewSession()
		c1 := env.mustDialWithCookie(env.cookie)
		c2 := env.mustDialWithCookie(cookie2)
		contains(t, readTextFrame(t, c1, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)
		contains(t, readTextFrame(t, c2, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)

		env.signOut(env.cookie)
		env.fake.setStats(
			`{"ID":"w1","Name":"shop-web-`+strings.Repeat("a", 12)+`","CPUPerc":"75.00%","MemUsage":"500MiB / 1GiB"}`,
			"w1 0 0",
		)

		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for {
			op, data, err := c1.Read(readCtx)
			if err != nil {
				if !errors.Is(err, io.EOF) || op != ws.OpClose {
					t.Fatalf("c1 after sign-out = (%v, %v), want (OpClose, io.EOF)", op, err)
				}
				break
			}
			if strings.Contains(string(data), "0.75 cores") {
				t.Fatalf("c1 received stats after sign-out: %s", string(data))
			}
		}

		deadline := time.Now().Add(2 * time.Second)
		var updated string
		for time.Now().Before(deadline) {
			updated = readTextFrame(t, c2, time.Until(deadline))
			if strings.Contains(updated, `<span class="usage__amount">0.75 cores</span>`) {
				break
			}
		}
		contains(t, updated, `<span class="usage__amount">0.75 cores</span>`)
		waitUntil(t, 2*time.Second, "1 valid client remaining", func() bool {
			return env.app.Resources.Clients() == 1
		})
	})
}

func TestResourcesKeepsSocketOnSessionLookupError(t *testing.T) {
	env := newResourceEnv(t, 50*time.Millisecond)
	conn := env.mustDial()
	contains(t, readTextFrame(t, conn, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)

	type readResult struct {
		op   ws.Opcode
		data string
		err  error
	}
	frames := make(chan readResult, 32)
	go func() {
		for {
			op, data, err := conn.Read(context.Background())
			frames <- readResult{op: op, data: string(data), err: err}
			if err != nil {
				return
			}
		}
	}()

	must(t, env.app, `ALTER TABLE sessions RENAME TO sessions_offline`)
	restored := false
	t.Cleanup(func() {
		if !restored {
			_, _ = env.app.DB.Write.Exec(`ALTER TABLE sessions_offline RENAME TO sessions`)
		}
	})

	waitUntil(t, 2*time.Second, "session lookup error logged", func() bool {
		return strings.Contains(env.logs.String(), "couldn't verify session for resource stats")
	})

	env.fake.setStats(
		`{"ID":"w1","Name":"shop-web-`+strings.Repeat("a", 12)+`","CPUPerc":"88.00%","MemUsage":"700MiB / 1GiB"}`,
		"w1 0 0",
	)

	time.Sleep(150 * time.Millisecond)

	if got := env.app.Resources.Clients(); got != 1 {
		t.Fatalf("clients during DB error = %d, want 1", got)
	}

	_, dialErr := env.dial(env.origin, env.cookie)
	var wsErr *ws.DialError
	if !errors.As(dialErr, &wsErr) || wsErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("handshake during DB error = %v, want 503", dialErr)
	}
	if got := env.app.Resources.Clients(); got != 1 {
		t.Fatalf("clients after refused handshake = %d, want 1", got)
	}

	for {
		select {
		case res := <-frames:
			if res.err != nil {
				t.Fatalf("socket closed during DB error: op=%v err=%v", res.op, res.err)
			}
			if strings.Contains(res.data, "0.88 cores") {
				t.Fatalf("pushed unverified stats during DB error: %s", res.data)
			}
		default:
			goto restore
		}
	}

restore:
	must(t, env.app, `ALTER TABLE sessions_offline RENAME TO sessions`)
	restored = true

	deadline := time.After(2 * time.Second)
	for {
		select {
		case res := <-frames:
			if res.err != nil {
				t.Fatalf("socket closed after DB recovery: op=%v err=%v", res.op, res.err)
			}
			if strings.Contains(res.data, `<span class="usage__amount">0.88 cores</span>`) {
				return
			}
		case <-deadline:
			t.Fatal("same socket did not resume receiving stats after DB recovery")
		}
	}
}

func TestResourcesStreamsInitialAndPeriodicUpdates(t *testing.T) {
	env := newResourceEnv(t, 60*time.Millisecond)
	conn := env.mustDial()

	first := readTextFrame(t, conn, 2*time.Second)
	contains(t, first,
		`<turbo-stream action="update" targets="[data-resources=&#39;shop&#39;]"><template>`,
		`<span class="usage__amount">0.12 cores</span>`,
		`<span class="usage__amount">300 MB</span>`,
		`<turbo-stream action="update" targets="[data-resources=&#39;blog&#39;]"><template><span class="muted">—</span></template></turbo-stream>`,
	)

	env.fake.setStats(
		`{"ID":"w1","Name":"shop-web-`+strings.Repeat("a", 12)+`","CPUPerc":"50.00%","MemUsage":"600MiB / 1GiB"}`,
		"w1 0 0",
	)

	deadline := time.Now().Add(2 * time.Second)
	var updated string
	for time.Now().Before(deadline) {
		updated = readTextFrame(t, conn, time.Until(deadline))
		if strings.Contains(updated, `<span class="usage__amount">0.5 cores</span>`) {
			break
		}
	}
	contains(t, updated,
		`<span class="usage__amount">0.5 cores</span>`,
		`<span class="usage__amount">600 MB</span>`,
	)
}

func TestResourcesDemandDrivenLifecycle(t *testing.T) {
	env := newResourceEnv(t, 60*time.Millisecond)

	time.Sleep(180 * time.Millisecond)
	if n := env.fake.statsCalls(); n != 0 {
		t.Fatalf("before any client connected: %d stats calls, want 0", n)
	}

	c1 := env.mustDial()
	frame1 := readTextFrame(t, c1, 2*time.Second)
	contains(t, frame1, `<span class="usage__amount">0.12 cores</span>`)
	if n := env.fake.statsCalls(); n < 1 {
		t.Fatalf("after first connect: %d stats calls", n)
	}

	c1.Close(ws.StatusNormalClosure, "")
	waitUntil(t, 2*time.Second, "0 clients after first disconnect", func() bool {
		return env.app.Resources.Clients() == 0
	})
	afterDisconnect := env.fake.statsCalls()
	time.Sleep(200 * time.Millisecond)
	if n := env.fake.statsCalls(); n != afterDisconnect {
		t.Fatalf("sampling continued after last disconnect: %d -> %d", afterDisconnect, n)
	}

	c2 := env.mustDial()
	frame2 := readTextFrame(t, c2, 2*time.Second)
	contains(t, frame2, `<span class="usage__amount">0.12 cores</span>`)
	if n := env.fake.statsCalls(); n <= afterDisconnect {
		t.Fatalf("sampling did not resume on reconnect: still %d", n)
	}
}

func TestResourcesCancelsInFlightOnLastDisconnect(t *testing.T) {
	env := newResourceEnv(t, 60*time.Millisecond)
	started := make(chan struct{}, 1)
	aborted := make(chan struct{}, 1)
	env.fake.setOnStats(func(ctx context.Context) dockercmd.Result {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			select {
			case aborted <- struct{}{}:
			default:
			}
			return dockercmd.Result{Code: dockercmd.TimedOut}
		case <-time.After(5 * time.Second):
			return dockercmd.Result{OK: true}
		}
	})

	conn := env.mustDial()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight stats call never started")
	}

	conn.Close(ws.StatusNormalClosure, "")
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight stats call was not cancelled on last disconnect")
	}

	waitUntil(t, 2*time.Second, "0 clients after cancel", func() bool {
		return env.app.Resources.Clients() == 0
	})
	time.Sleep(150 * time.Millisecond)
	if n := env.fake.statsCalls(); n != 1 {
		t.Errorf("stats calls after cancellation = %d, want 1", n)
	}
	if env.logs.Len() != 0 {
		t.Errorf("unexpected warning logs on disconnect cancel: %s", env.logs.String())
	}
}

func TestResourcesConcurrentClients(t *testing.T) {
	t.Run("reuses fresh cache for second client", func(t *testing.T) {
		env := newResourceEnv(t, 2*time.Second)
		c1 := env.mustDial()
		contains(t, readTextFrame(t, c1, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)
		if n := env.fake.statsCalls(); n != 1 {
			t.Fatalf("after first client: %d stats calls, want 1", n)
		}

		c2 := env.mustDial()
		contains(t, readTextFrame(t, c2, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)
		if n := env.fake.statsCalls(); n != 1 {
			t.Fatalf("second client triggered extra stats call: %d, want 1", n)
		}
	})

	t.Run("keeps sampling until last client disconnects", func(t *testing.T) {
		env := newResourceEnv(t, 60*time.Millisecond)
		c1 := env.mustDial()
		contains(t, readTextFrame(t, c1, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)
		c2 := env.mustDial()
		contains(t, readTextFrame(t, c2, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)
		waitUntil(t, 2*time.Second, "2 clients", func() bool {
			return env.app.Resources.Clients() == 2
		})

		c1.Close(ws.StatusNormalClosure, "")
		waitUntil(t, 2*time.Second, "1 client", func() bool {
			return env.app.Resources.Clients() == 1
		})

		env.fake.setStats(
			`{"ID":"w1","Name":"shop-web-`+strings.Repeat("a", 12)+`","CPUPerc":"75.00%","MemUsage":"500MiB / 1GiB"}`,
			"w1 0 0",
		)
		deadline := time.Now().Add(2 * time.Second)
		var updated string
		for time.Now().Before(deadline) {
			updated = readTextFrame(t, c2, time.Until(deadline))
			if strings.Contains(updated, `<span class="usage__amount">0.75 cores</span>`) {
				break
			}
		}
		contains(t, updated, `<span class="usage__amount">0.75 cores</span>`)

		c2.Close(ws.StatusNormalClosure, "")
		waitUntil(t, 2*time.Second, "0 clients", func() bool {
			return env.app.Resources.Clients() == 0
		})
		afterBoth := env.fake.statsCalls()
		time.Sleep(200 * time.Millisecond)
		if n := env.fake.statsCalls(); n != afterBoth {
			t.Fatalf("sampling continued after both clients left: %d -> %d", afterBoth, n)
		}
	})
}

func TestResourcesCleanShutdown(t *testing.T) {
	env := newResourceEnv(t, 60*time.Millisecond)
	conn := env.mustDial()
	contains(t, readTextFrame(t, conn, 2*time.Second), `<span class="usage__amount">0.12 cores</span>`)

	env.app.Resources.Close()
	env.cancelRun()

	readCtx, cancelRead := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelRead()
	op, _, err := conn.Read(readCtx)
	if !errors.Is(err, io.EOF) || op != ws.OpClose {
		t.Errorf("read after Close = (%v, %v), want (OpClose, io.EOF)", op, err)
	}

	select {
	case <-env.runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on shutdown")
	}

	env.app.Resources.Close()
	after := env.fake.statsCalls()
	time.Sleep(150 * time.Millisecond)
	if n := env.fake.statsCalls(); n != after {
		t.Errorf("stats calls after shutdown: %d -> %d", after, n)
	}
	if env.logs.Len() != 0 {
		t.Errorf("unexpected warning logs on shutdown: %s", env.logs.String())
	}
}
