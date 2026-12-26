package kamalproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
)

const (
	state         = "/home/kamal-proxy/.config/kamal-proxy/kamal-proxy.state"
	defaultBuffer = 1048576
)

type Failed string

func (f Failed) Error() string { return string(f) }

type TargetOptions struct {
	HealthCheck struct {
		Path     string `json:"path"`
		Port     int    `json:"port"`
		Host     string `json:"host"`
		Interval int64  `json:"interval"`
		Timeout  int64  `json:"timeout"`
	} `json:"health_check_config"`
	ResponseTimeout    int64    `json:"response_timeout"`
	BufferRequests     bool     `json:"buffer_requests"`
	BufferResponses    bool     `json:"buffer_responses"`
	MaxMemoryBuffer    int64    `json:"max_memory_buffer_size"`
	MaxRequestBody     int64    `json:"max_request_body_size"`
	MaxResponseBody    int64    `json:"max_response_body_size"`
	LogRequestHeaders  []string `json:"log_request_headers"`
	LogResponseHeaders []string `json:"log_response_headers"`
	ForwardHeaders     bool     `json:"forward_headers"`
}

type Service struct {
	Name    string
	Hosts   []string
	Target  string
	Options TargetOptions
}

type Proxy struct {
	Docker dockercmd.Runner
}

func (p Proxy) ReadState(ctx context.Context) (map[string]Service, error) {
	ran := p.Docker.Run(ctx, []string{"exec", "kamal-proxy", "cat", state}, dockercmd.Opts{Timeout: 10 * time.Second})
	if !ran.OK {
		out := strings.TrimSpace(ran.Output)
		if len(out) > 300 {
			out = out[:297] + "..."
		}
		return nil, Failed("couldn't read kamal-proxy's state: " + out)
	}
	var raw []struct {
		Name    string `json:"name"`
		Options struct {
			Hosts []string `json:"hosts"`
		} `json:"options"`
		ActiveTargets []string      `json:"active_targets"`
		TargetOptions TargetOptions `json:"target_options"`
	}
	if json.Unmarshal([]byte(ran.Output), &raw) != nil {
		return nil, Failed("kamal-proxy's state isn't JSON")
	}
	services := map[string]Service{}
	for _, s := range raw {
		svc := Service{Name: s.Name, Hosts: s.Options.Hosts, Options: s.TargetOptions}
		if len(s.ActiveTargets) > 0 {
			svc.Target = s.ActiveTargets[0]
		}
		services[s.Name] = svc
	}
	return services, nil
}

func DeployArgs(name string, s Service, hosts []string) []string {
	o := s.Options
	args := []string{"kamal-proxy", "deploy", name, "--target", s.Target}
	for _, host := range hosts {
		args = append(args, "--host", host)
	}
	path := o.HealthCheck.Path
	if path == "" {
		path = "/up"
	}
	args = append(args, "--health-check-path", path)
	if o.HealthCheck.Port > 0 {
		args = append(args, "--health-check-port", fmt.Sprint(o.HealthCheck.Port))
	}
	if o.HealthCheck.Host != "" {
		args = append(args, "--health-check-host", o.HealthCheck.Host)
	}
	args = append(args, "--health-check-interval", ms(o.HealthCheck.Interval), "--health-check-timeout", ms(o.HealthCheck.Timeout), "--target-timeout", ms(o.ResponseTimeout))
	if o.BufferRequests {
		args = append(args, "--buffer-requests")
	}
	if o.BufferResponses {
		args = append(args, "--buffer-responses")
	}
	if o.MaxMemoryBuffer > 0 && o.MaxMemoryBuffer != defaultBuffer {
		args = append(args, "--buffer-memory", fmt.Sprint(o.MaxMemoryBuffer))
	}
	if o.MaxRequestBody > 0 {
		args = append(args, "--max-request-body", fmt.Sprint(o.MaxRequestBody))
	}
	if o.MaxResponseBody > 0 {
		args = append(args, "--max-response-body", fmt.Sprint(o.MaxResponseBody))
	}
	for _, header := range o.LogRequestHeaders {
		args = append(args, "--log-request-header", header)
	}
	for _, header := range o.LogResponseHeaders {
		args = append(args, "--log-response-header", header)
	}
	return append(args, fmt.Sprintf("--forward-headers=%t", o.ForwardHeaders))
}

var shellSafe = regexp.MustCompile(`^[\w.:/=@-]+$`)

func DeployCommand(name string, s Service, hosts []string) string {
	args := DeployArgs(name, s, hosts)
	for i, a := range args {
		if !shellSafe.MatchString(a) {
			args[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(args, " ")
}

func (p Proxy) SetHosts(ctx context.Context, name string, s Service, hosts []string) error {
	if len(hosts) == 0 {
		return Failed("refusing to route kamal-proxy with no hosts")
	}
	args := append([]string{"exec", "kamal-proxy"}, DeployArgs(name, s, hosts)...)
	ran := p.Docker.Run(ctx, args, dockercmd.Opts{Timeout: 2 * time.Minute})
	if ran.OK {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(ran.Output), "\n")
	msg := strings.TrimSpace(strings.Join(lines[max(0, len(lines)-3):], "\n"))
	if len(msg) > 500 {
		msg = msg[:497] + "..."
	}
	return Failed("kamal-proxy didn't update hosts: " + msg)
}

func ms(ns int64) string { return fmt.Sprintf("%dms", ns/1_000_000) }
