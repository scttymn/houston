package kamalproxy_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttymn/houston/mission_control/app/services/dockercmd/dockercmdtest"
	"github.com/scttymn/houston/mission_control/app/services/kamalproxy"
)

func sampleOptions() kamalproxy.TargetOptions {
	var o kamalproxy.TargetOptions
	o.HealthCheck.Path = "/health"
	o.HealthCheck.Port = 3000
	o.HealthCheck.Host = "shop.internal"
	o.HealthCheck.Interval = 1_000_000_000
	o.HealthCheck.Timeout = 5_000_000_000
	o.ResponseTimeout = 30_000_000_000
	o.BufferRequests = true
	o.BufferResponses = true
	o.MaxMemoryBuffer = 2_097_152
	o.MaxRequestBody = 10_485_760
	o.MaxResponseBody = 20_971_520
	o.LogRequestHeaders = []string{"Cache-Control", "X-Weird Header", "X-It's"}
	o.LogResponseHeaders = []string{"X-Resp"}
	o.ForwardHeaders = true
	return o
}

func TestReadState(t *testing.T) {
	ctx := context.Background()
	raw, _ := json.Marshal([]map[string]any{
		{
			"name":           "shop-web",
			"options":        map[string]any{"hosts": []string{"shop.svnmns.com", "shop.example.com"}},
			"active_targets": []string{"abc123:3000", "def456:3000"},
			"target_options": map[string]any{
				"health_check_config":    map[string]any{"path": "/up", "port": 3000, "host": "shop.internal", "interval": 1_000_000_000, "timeout": 5_000_000_000},
				"response_timeout":       30_000_000_000,
				"buffer_requests":        true,
				"buffer_responses":       false,
				"max_memory_buffer_size": 1_048_576,
				"max_request_body_size":  100,
				"max_response_body_size": 200,
				"log_request_headers":    []string{"User-Agent"},
				"log_response_headers":   []string{"X-Trace"},
				"forward_headers":        true,
			},
		},
		{
			"name":    "idle-web",
			"options": map[string]any{"hosts": []string{"idle.svnmns.com"}},
		},
	})
	docker := &dockercmdtest.Fake{}
	docker.On(dockercmdtest.OK(string(raw)), "exec", "kamal-proxy", "cat")
	p := kamalproxy.Proxy{Docker: docker}

	got, err := p.ReadState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d services, want 2", len(got))
	}
	shop := got["shop-web"]
	if shop.Name != "shop-web" || shop.Target != "abc123:3000" || !slices.Equal(shop.Hosts, []string{"shop.svnmns.com", "shop.example.com"}) ||
		shop.Options.HealthCheck.Path != "/up" || shop.Options.HealthCheck.Port != 3000 || shop.Options.HealthCheck.Host != "shop.internal" ||
		shop.Options.HealthCheck.Interval != 1_000_000_000 || shop.Options.HealthCheck.Timeout != 5_000_000_000 ||
		shop.Options.ResponseTimeout != 30_000_000_000 || !shop.Options.BufferRequests || shop.Options.BufferResponses ||
		shop.Options.MaxMemoryBuffer != 1_048_576 || shop.Options.MaxRequestBody != 100 || shop.Options.MaxResponseBody != 200 ||
		!slices.Equal(shop.Options.LogRequestHeaders, []string{"User-Agent"}) || !slices.Equal(shop.Options.LogResponseHeaders, []string{"X-Trace"}) ||
		!shop.Options.ForwardHeaders {
		t.Errorf("shop = %+v", shop)
	}
	if got["idle-web"].Target != "" {
		t.Errorf("idle target = %q, want empty", got["idle-web"].Target)
	}
	if calls := docker.Calls(); len(calls) != 1 || calls[0].Timeout != 10*time.Second ||
		!slices.Equal(calls[0].Args, []string{"exec", "kamal-proxy", "cat", "/home/kamal-proxy/.config/kamal-proxy/kamal-proxy.state"}) {
		t.Errorf("calls = %+v", calls)
	}
}

func TestReadStateErrors(t *testing.T) {
	ctx := context.Background()

	dockerFail := &dockercmdtest.Fake{}
	dockerFail.On(dockercmdtest.Fail(1, strings.Repeat("x", 350)), "exec", "kamal-proxy", "cat")
	_, err := (kamalproxy.Proxy{Docker: dockerFail}).ReadState(ctx)
	var failed kamalproxy.Failed
	if !errors.As(err, &failed) || !strings.HasPrefix(string(failed), "couldn't read kamal-proxy's state: ") || !strings.HasSuffix(string(failed), "...") {
		t.Errorf("docker fail = %v", err)
	}

	dockerBadJSON := &dockercmdtest.Fake{}
	dockerBadJSON.On(dockercmdtest.OK("not-json"), "exec", "kamal-proxy", "cat")
	_, err = (kamalproxy.Proxy{Docker: dockerBadJSON}).ReadState(ctx)
	if !errors.As(err, &failed) || string(failed) != "kamal-proxy's state isn't JSON" {
		t.Errorf("bad json = %v", err)
	}
}

func TestDeployArgsAndCommand(t *testing.T) {
	s := kamalproxy.Service{Name: "shop-web", Target: "abc:80", Options: sampleOptions()}
	args := kamalproxy.DeployArgs("shop-web", s, []string{"shop.svnmns.com", "shop.example.com"})
	wantArgs := []string{
		"kamal-proxy", "deploy", "shop-web", "--target", "abc:80",
		"--host", "shop.svnmns.com", "--host", "shop.example.com",
		"--health-check-path", "/health",
		"--health-check-port", "3000",
		"--health-check-host", "shop.internal",
		"--health-check-interval", "1000ms",
		"--health-check-timeout", "5000ms",
		"--target-timeout", "30000ms",
		"--buffer-requests", "--buffer-responses",
		"--buffer-memory", "2097152",
		"--max-request-body", "10485760",
		"--max-response-body", "20971520",
		"--log-request-header", "Cache-Control",
		"--log-request-header", "X-Weird Header",
		"--log-request-header", "X-It's",
		"--log-response-header", "X-Resp",
		"--forward-headers=true",
	}
	if !slices.Equal(args, wantArgs) {
		t.Errorf("DeployArgs =\n%q\nwant\n%q", args, wantArgs)
	}

	cmd := kamalproxy.DeployCommand("shop-web", s, []string{"shop.svnmns.com"})
	if !strings.Contains(cmd, "--log-request-header 'X-Weird Header'") || !strings.Contains(cmd, `--log-request-header 'X-It'\''s'`) || !strings.Contains(cmd, "--log-request-header Cache-Control") {
		t.Errorf("DeployCommand = %s", cmd)
	}

	var defOpts kamalproxy.TargetOptions
	defOpts.MaxMemoryBuffer = 1_048_576
	defCmd := kamalproxy.DeployCommand("catch", kamalproxy.Service{Target: "t:80", Options: defOpts}, nil)
	if !strings.Contains(defCmd, "--health-check-path /up") || strings.Contains(defCmd, "--host") || strings.Contains(defCmd, "--buffer-memory") || !strings.HasSuffix(defCmd, "--forward-headers=false") {
		t.Errorf("default DeployCommand = %s", defCmd)
	}
}

func TestSetHosts(t *testing.T) {
	ctx := context.Background()
	docker := &dockercmdtest.Fake{}
	p := kamalproxy.Proxy{Docker: docker}
	s := kamalproxy.Service{Name: "shop-web", Target: "abc:80", Options: sampleOptions()}

	err := p.SetHosts(ctx, "shop-web", s, nil)
	var failed kamalproxy.Failed
	if !errors.As(err, &failed) || string(failed) != "refusing to route kamal-proxy with no hosts" {
		t.Fatalf("empty hosts = %v", err)
	}
	if len(docker.Calls()) != 0 {
		t.Fatalf("empty hosts ran docker: %+v", docker.Calls())
	}

	if err := p.SetHosts(ctx, "shop-web", s, []string{"shop.example.com"}); err != nil {
		t.Fatal(err)
	}
	calls := docker.Calls()
	if len(calls) != 1 || calls[0].Timeout != 2*time.Minute {
		t.Fatalf("calls = %+v", calls)
	}
	wantPrefix := []string{"exec", "kamal-proxy", "kamal-proxy", "deploy", "shop-web", "--target", "abc:80", "--host", "shop.example.com"}
	if !slices.Equal(calls[0].Args[:len(wantPrefix)], wantPrefix) {
		t.Errorf("args = %q", calls[0].Args)
	}
	if !slices.Contains(calls[0].Args, "X-Weird Header") {
		t.Errorf("expected unquoted direct exec arg, got %q", calls[0].Args)
	}

	failDocker := &dockercmdtest.Fake{}
	failDocker.On(dockercmdtest.Fail(1, "line1\nline2\nline3\nline4\nline5"), "exec", "kamal-proxy", "kamal-proxy")
	err = (kamalproxy.Proxy{Docker: failDocker}).SetHosts(ctx, "shop-web", s, []string{"shop.example.com"})
	if !errors.As(err, &failed) || string(failed) != "kamal-proxy didn't update hosts: line3\nline4\nline5" {
		t.Errorf("fail = %v", err)
	}

	longDocker := &dockercmdtest.Fake{}
	longDocker.On(dockercmdtest.Fail(1, strings.Repeat("e", 600)), "exec", "kamal-proxy", "kamal-proxy")
	err = (kamalproxy.Proxy{Docker: longDocker}).SetHosts(ctx, "shop-web", s, []string{"shop.example.com"})
	if !errors.As(err, &failed) || !strings.HasPrefix(string(failed), "kamal-proxy didn't update hosts: ") || !strings.HasSuffix(string(failed), "...") {
		t.Errorf("long fail = %v", err)
	}
}
