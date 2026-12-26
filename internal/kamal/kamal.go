package kamal

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/template"
	"github.com/compose-spec/compose-go/v2/types"
	"go.yaml.in/yaml/v3"

	"github.com/scttymn/houston/internal/project"
)

const (
	host             = "127.0.0.1"
	sshKey           = "/ssh/id_ed25519"
	registry         = "127.0.0.1:5000"
	registryUser     = "houston"
	registryPassword = "KAMAL_REGISTRY_PASSWORD"
	carrierPrefix    = "HOUSTON_S_"
)

type Target struct {
	BaseDomain   string
	Hosts        []string
	Arch         string
	Generation   int
	ExcludeHosts []string
	ExtraHosts   []string
}

type Names struct {
	Project    string
	Generation int
}

func (n Names) Volume(volume string) string {
	if n.Generation <= 1 {
		return n.Project + "_" + volume
	}
	return fmt.Sprintf("%s.g%d_%s", n.Project, n.Generation, volume)
}

func (n Names) Accessory(service string) string {
	if n.Generation <= 1 {
		return service
	}
	return fmt.Sprintf("%s-g%d", service, n.Generation)
}

func (n Names) Container(service string) string { return n.Project + "-" + n.Accessory(service) }

func Accessories(p *project.Project, generation int) []string {
	n := Names{Project: p.Name, Generation: generation}
	var out []string
	for name := range p.Compose.Services {
		if name != p.AppService {
			out = append(out, n.Container(name))
		}
	}
	sort.Strings(out)
	return out
}

func (n Names) VolumePrefix() string { return n.Volume("") }

var (
	labelRE      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	secretNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	nonNameRE    = regexp.MustCompile(`[^A-Za-z0-9_]`)
	exactRE      = regexp.MustCompile(`^\$(?:([A-Za-z_][A-Za-z0-9_]*)|\{([A-Za-z_][A-Za-z0-9_]*)(?::?\?[^}]*)?\})$`)
)

type deployYAML struct {
	Service     string               `yaml:"service"`
	Image       string               `yaml:"image"`
	Servers     map[string]role      `yaml:"servers"`
	Proxy       proxy                `yaml:"proxy"`
	Registry    registryConfig       `yaml:"registry"`
	Builder     map[string]string    `yaml:"builder"`
	SSH         sshConfig            `yaml:"ssh"`
	Labels      map[string]string    `yaml:"labels,omitempty"`
	Env         *env                 `yaml:"env,omitempty"`
	Volumes     []string             `yaml:"volumes,omitempty"`
	Accessories map[string]accessory `yaml:"accessories,omitempty"`
}

type role struct {
	Hosts   []string          `yaml:"hosts"`
	Cmd     string            `yaml:"cmd,omitempty"`
	Options map[string]string `yaml:"options,omitempty"`
}

type proxy struct {
	Hosts       []string          `yaml:"hosts"`
	SSL         bool              `yaml:"ssl"`
	AppPort     int               `yaml:"app_port"`
	Healthcheck map[string]string `yaml:"healthcheck"`
	Run         map[string]bool   `yaml:"run"`
}

type registryConfig struct {
	Server   string   `yaml:"server"`
	Username string   `yaml:"username"`
	Password []string `yaml:"password"`
}

type sshConfig struct {
	User     string   `yaml:"user"`
	KeysOnly bool     `yaml:"keys_only"`
	Keys     []string `yaml:"keys"`
}

type env struct {
	Clear  map[string]string `yaml:"clear,omitempty"`
	Secret []string          `yaml:"secret,omitempty"`
}

type accessory struct {
	Labels  map[string]string `yaml:"labels,omitempty"`
	Image   string            `yaml:"image"`
	Host    string            `yaml:"host"`
	Cmd     string            `yaml:"cmd,omitempty"`
	Env     *env              `yaml:"env,omitempty"`
	Volumes []string          `yaml:"volumes,omitempty"`
	Options map[string]string `yaml:"options,omitempty"`
}

func Config(p *project.Project, t Target) ([]byte, error) {
	var ps problems
	checkTarget(t, &ps)
	g := newGenerator(p, t.Generation, &ps)
	cfg := g.config(t)
	if len(ps) > 0 {
		return nil, ps.errors(p)
	}
	out, err := yaml.Marshal(escapeERB(cfg))
	if err != nil {
		return nil, err
	}
	return out, nil
}

func SecretsFile(p *project.Project) ([]byte, error) {
	var ps problems
	g := newGenerator(p, 1, &ps)
	g.config(Target{})
	if len(ps) > 0 {
		return nil, ps.errors(p)
	}
	names := []string{registryPassword}
	for name := range g.secretNames {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# Written by houston deploy. Values come from Mission Control through the\n")
	b.WriteString("# environment; printenv's output is never substituted again.\n")
	for _, name := range names {
		fmt.Fprintf(&b, "%s=$(printenv %s%s)\n", name, carrierPrefix, name)
	}
	return []byte(b.String()), nil
}

func checkTarget(t Target, ps *problems) {
	if len(t.Hosts) > 0 {
		for _, h := range t.Hosts {
			if !validDomain(h) {
				ps.add("", "the host %q isn't a lowercase hostname", h)
			}
		}
	} else if !validDomain(t.BaseDomain) {
		ps.add("", "the base domain %q isn't a lowercase hostname", t.BaseDomain)
	}
	if t.Arch != "amd64" && t.Arch != "arm64" {
		ps.add("", "the server's architecture %q isn't amd64 or arm64", t.Arch)
	}
}

func validDomain(s string) bool {
	labels := strings.Split(s, ".")
	if len(labels) < 2 || len(s) > 253 {
		return false
	}
	for _, l := range labels {
		if !labelRE.MatchString(l) {
			return false
		}
	}
	return true
}

type generator struct {
	p           *project.Project
	names       Names
	ps          *problems
	kinds       map[string]project.VariableKind
	hosts       map[string]string
	secretNames map[string]secretUse
}

type secretUse struct {
	path     string
	shared   bool
	template string
}

func newGenerator(p *project.Project, generation int, ps *problems) *generator {
	g := &generator{p: p, names: Names{Project: p.Name, Generation: generation}, ps: ps, kinds: map[string]project.VariableKind{},
		hosts: map[string]string{}, secretNames: map[string]secretUse{}}
	for _, v := range p.Variables {
		g.kinds[v.Name] = v.Kind
	}
	for name := range p.Compose.Services {
		g.hosts[project.HostVar(name)] = g.names.Container(name)
	}
	return g
}

func (g *generator) config(t Target) deployYAML {
	p := g.p
	cfg := deployYAML{
		Service: p.Name,
		Image:   p.Name,
		Proxy: proxy{
			Hosts:       copyHosts(proxyHosts(p, t), t),
			AppPort:     p.AppPort,
			Healthcheck: map[string]string{"path": p.Houston.Health},
			Run:         map[string]bool{"publish": false},
		},
		Registry: registryConfig{Server: registry, Username: registryUser, Password: []string{registryPassword}},
		Builder:  map[string]string{"arch": t.Arch},
		SSH:      sshConfig{User: "houston", KeysOnly: true, Keys: []string{sshKey}},
	}
	if g.names.Generation > 1 {
		cfg.Labels = map[string]string{GenerationLabel: strconv.Itoa(g.names.Generation)}
	}

	for _, name := range sortedServices(p) {
		svc := p.Compose.Services[name]
		path := "services." + name
		e := g.env(name, svc.Environment)
		volumes := g.volumes(svc)
		cmd := g.command(path+".command", svc.Command)
		if name == p.AppService {
			cfg.Servers = map[string]role{"web": {Hosts: []string{host}, Cmd: cmd, Options: limits(svc)}}
			cfg.Env = e
			cfg.Volumes = volumes
			continue
		}
		if cfg.Accessories == nil {
			cfg.Accessories = map[string]accessory{}
		}
		acc := accessory{
			Image:   g.plain(path+".image", svc.Image, true),
			Host:    host,
			Cmd:     cmd,
			Env:     e,
			Volumes: volumes,
			Options: withLimits(g.healthOptions(path+".healthcheck", svc.HealthCheck), svc),
		}
		acc.Labels = map[string]string{ConfigLabel: configHash(acc)}
		cfg.Accessories[g.names.Accessory(name)] = acc
	}
	return cfg
}

func configHash(a accessory) string {
	data, err := yaml.Marshal(a)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sortedServices(p *project.Project) []string {
	var names []string
	for name := range p.Compose.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func copyHosts(hosts []string, t Target) []string {
	if len(t.ExcludeHosts) == 0 && len(t.ExtraHosts) == 0 {
		return hosts
	}
	kept := make([]string, 0, len(hosts)+len(t.ExtraHosts))
	for _, h := range hosts {
		if !slices.Contains(t.ExcludeHosts, h) {
			kept = append(kept, h)
		}
	}
	return append(kept, t.ExtraHosts...)
}

func Hosts(p *project.Project, t Target) []string { return copyHosts(proxyHosts(p, t), t) }

func proxyHosts(p *project.Project, t Target) []string {
	if len(t.Hosts) > 0 {
		hosts := make([]string, 0, len(t.Hosts))
		seen := map[string]bool{}
		for _, h := range t.Hosts {
			if !seen[h] {
				seen[h] = true
				hosts = append(hosts, h)
			}
		}
		return hosts
	}
	var hosts []string
	seen := map[string]bool{}
	if p.Houston.DefaultSubdomain == nil || *p.Houston.DefaultSubdomain {
		own := p.Name + "." + t.BaseDomain
		hosts = append(hosts, own)
		seen[own] = true
	}
	for _, d := range p.Houston.Domains {
		if !seen[d] {
			seen[d] = true
			hosts = append(hosts, d)
		}
	}
	return hosts
}

func (g *generator) env(service string, environment types.MappingWithEquals) *env {
	e := &env{Clear: map[string]string{}}
	keys := make([]string, 0, len(environment))
	for k := range environment {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		path := "services." + service + ".environment." + key
		value := environment[key]
		if value == nil {
			g.ps.add(path, "give it a value (%s: ${%s}); on the server there's no shell environment to pass it through", key, key)
			continue
		}
		if !g.referencesSecret(*value) {
			resolved := g.resolveHosts(path, *value)
			if why := uncarriable(resolved); why != "" {
				g.ps.add(path, "%s", why)
				continue
			}
			e.Clear[key] = resolved
			continue
		}
		if !secretNameRE.MatchString(key) {
			g.ps.add(path, "a variable holding a secret needs a name made of letters, digits and _")
			continue
		}
		name, shared := g.secretName(service, key, *value)
		if other, taken := g.secretNames[name]; taken && !(shared && other.shared) {
			g.ps.add(path, "its secret would be named %s, like %s; rename one", name, other.path)
			if !other.shared {
				g.ps.add(other.path, "its secret would be named %s, like %s; rename one", name, path)
			}
			continue
		}
		if name == registryPassword {
			g.ps.add(path, "%s is reserved for Houston's registry login", name)
			continue
		}
		if _, seen := g.secretNames[name]; !seen {
			g.secretNames[name] = secretUse{path: path, shared: shared, template: *value}
		}
		if name == key {
			e.Secret = append(e.Secret, key)
		} else {
			e.Secret = append(e.Secret, key+":"+name)
		}
	}
	if len(e.Clear) == 0 {
		e.Clear = nil
	}
	if e.Clear == nil && e.Secret == nil {
		return nil
	}
	return e
}

func (g *generator) secretName(service, key, value string) (name string, shared bool) {
	if m := exactRE.FindStringSubmatch(value); m != nil {
		return m[1] + m[2], true
	}
	return strings.ToUpper(nonNameRE.ReplaceAllString(service, "_")) + "__" + strings.ToUpper(key), false
}

func (g *generator) referencesSecret(s string) bool {
	for name := range template.ExtractVariables(map[string]any{"v": s}, template.DefaultPattern) {
		if kind, known := g.kinds[name]; !known || kind == project.Secret {
			return true
		}
	}
	return false
}

func (g *generator) resolveHosts(path, s string) string {
	out, err := template.Substitute(s, func(name string) (string, bool) {
		v, ok := g.hosts[name]
		return v, ok
	})
	if err != nil {
		g.ps.add(path, "%v", err)
	}
	return out
}

func (g *generator) plain(path, s string, option bool) string {
	if g.referencesSecret(s) {
		g.ps.add(path, "a secret can only reach the server as environment: put it in environment and refer to it as $$NAME")
		return ""
	}
	out := g.resolveHosts(path, s)
	if option && strings.Contains(out, "${") {
		g.ps.add(path, "write $$NAME instead of $${NAME}: Kamal would let the server's shell expand ${NAME} before the container sees it")
		return ""
	}
	return out
}

func (g *generator) command(path string, args types.ShellCommand) string {
	if len(args) == 0 {
		return ""
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		if g.referencesSecret(a) {
			g.ps.add(path, "a secret can only reach the server as environment: put it in environment and refer to it as $$NAME")
			return ""
		}
		quoted[i] = shellQuote(g.resolveHosts(path, a))
	}
	return strings.Join(quoted, " ")
}

var safeArgRE = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellQuote(s string) string {
	if safeArgRE.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (g *generator) healthOptions(path string, h *types.HealthCheckConfig) map[string]string {
	if h == nil || h.Disable || len(h.Test) == 0 || h.Test[0] == "NONE" {
		return nil
	}
	var cmd string
	switch h.Test[0] {
	case "CMD-SHELL":
		cmd = strings.Join(h.Test[1:], " ")
	case "CMD":
		quoted := make([]string, len(h.Test)-1)
		for i, a := range h.Test[1:] {
			quoted[i] = shellQuote(a)
		}
		cmd = strings.Join(quoted, " ")
	default:
		cmd = strings.Join(h.Test, " ")
	}
	cmd = g.plain(path+".test", cmd, true)
	if cmd == "" {
		return nil
	}
	opts := map[string]string{"health-cmd": cmd}
	duration := func(key string, d *types.Duration) {
		if d != nil {
			opts[key] = d.String()
		}
	}
	duration("health-interval", h.Interval)
	duration("health-timeout", h.Timeout)
	duration("health-start-period", h.StartPeriod)
	duration("health-start-interval", h.StartInterval)
	if h.Retries != nil {
		opts["health-retries"] = strconv.FormatUint(*h.Retries, 10)
	}
	return opts
}

func (g *generator) volumes(svc types.ServiceConfig) []string {
	var out []string
	for _, v := range svc.Volumes {
		if v.Type != types.VolumeTypeVolume {
			continue
		}
		spec := g.names.Volume(v.Source) + ":" + v.Target
		if v.ReadOnly {
			spec += ":ro"
		}
		out = append(out, spec)
	}
	return out
}

func withLimits(opts map[string]string, svc types.ServiceConfig) map[string]string {
	l := limits(svc)
	if len(l) == 0 {
		return opts
	}
	if opts == nil {
		opts = map[string]string{}
	}
	for k, v := range l {
		opts[k] = v
	}
	return opts
}

func limits(svc types.ServiceConfig) map[string]string {
	if svc.Deploy == nil || svc.Deploy.Resources.Limits == nil {
		return nil
	}
	l := svc.Deploy.Resources.Limits
	opts := map[string]string{}
	if l.NanoCPUs > 0 {
		opts["cpus"] = strconv.FormatFloat(float64(l.NanoCPUs), 'f', -1, 32)
	}
	if l.MemoryBytes > 0 {
		opts["memory"] = memory(int64(l.MemoryBytes))
	}
	if len(opts) == 0 {
		return nil
	}
	return opts
}

func memory(b int64) string {
	for _, u := range []struct {
		size   int64
		suffix string
	}{{1 << 30, "g"}, {1 << 20, "m"}, {1 << 10, "k"}} {
		if b%u.size == 0 {
			return strconv.FormatInt(b/u.size, 10) + u.suffix
		}
	}
	return strconv.FormatInt(b, 10)
}

func escapeERB(cfg deployYAML) any {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		panic(err)
	}
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		panic(err)
	}
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode {
			n.Value = strings.ReplaceAll(n.Value, "<%", "<%%")
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(&node)
	return &node
}

type problems []project.Problem

func (ps *problems) add(path, format string, args ...any) {
	*ps = append(*ps, project.Problem{Path: path, Msg: fmt.Sprintf(format, args...)})
}

func (ps problems) errors(p *project.Project) error {
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].Path < ps[j].Path })
	file := "compose.yml"
	if len(p.Compose.ComposeFiles) > 0 {
		file = filepath.Base(p.Compose.ComposeFiles[0])
	}
	return &project.Errors{File: file, Problems: ps}
}

func CarrierValue(v string) (string, error) {
	if why := uncarriable(v); why != "" {
		return "", fmt.Errorf("%s", why)
	}
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == '$' && (i+1 == len(v) || v[i+1] != '(') {
			b.WriteByte('\\')
		}
		b.WriteByte(v[i])
	}
	return b.String(), nil
}

func uncarriable(v string) string {
	for _, r := range v {
		switch {
		case r == '\\':
			return "Kamal can't pass a backslash through to the container unchanged"
		case r < 0x20 || r == 0x7f:
			return "Kamal can't pass a line break, tab or other control character through to the container unchanged (base64-encode the value instead)"
		}
	}
	return ""
}

func ResolveSecrets(p *project.Project, generation int, lookup func(string) (string, bool)) (map[string]string, error) {
	var ps problems
	g := newGenerator(p, generation, &ps)
	g.config(Target{})
	if len(ps) > 0 {
		return nil, ps.errors(p)
	}
	mapping := func(name string) (string, bool) {
		if host, ok := g.hosts[name]; ok {
			return host, true
		}
		if v, ok := lookup(name); ok {
			return v, true
		}
		return "", false
	}
	out := map[string]string{registryPassword: registryUser}
	for name, use := range g.secretNames {
		v, err := template.Substitute(use.template, mapping)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", use.path, err)
		}
		out[name] = v
	}
	return out, nil
}

func AppEnv(p *project.Project, generation int, secrets map[string]string) (map[string]string, error) {
	var ps problems
	g := newGenerator(p, generation, &ps)
	cfg := g.config(Target{})
	if len(ps) > 0 {
		return nil, ps.errors(p)
	}
	env := map[string]string{}
	if cfg.Env == nil {
		return env, nil
	}
	for k, v := range cfg.Env.Clear {
		env[k] = v
	}
	for _, entry := range cfg.Env.Secret {
		key, name, aliased := strings.Cut(entry, ":")
		if !aliased {
			name = key
		}
		v, ok := secrets[name]
		if !ok {
			return nil, fmt.Errorf("no value resolved for secret %s", name)
		}
		env[key] = v
	}
	return env, nil
}

func AppVolumes(p *project.Project, generation int) []string {
	var ps problems
	return newGenerator(p, generation, &ps).volumes(p.Compose.Services[p.AppService])
}

const GenerationLabel = "houston.generation"

const ConfigLabel = "houston.config"

func AccessoryLabels(p *project.Project, generation int) map[string]string {
	var ps problems
	cfg := newGenerator(p, generation, &ps).config(Target{})
	out := map[string]string{}
	for name, a := range cfg.Accessories {
		out[name] = a.Labels[ConfigLabel]
	}
	return out
}
