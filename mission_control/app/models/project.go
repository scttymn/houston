package models

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/scttymn/gantry/db"
)

type RetiringDomainState string

const (
	DomainRetiring RetiringDomainState = "retiring"
	DomainRemoving RetiringDomainState = "removing"
)

// The projects table's JSON columns.
type (
	Names           = db.JSON[[]string]
	RetiringDomains = db.JSON[map[string]RetiringDomainState]
	Variables       = db.JSON[[]Variable]
	Volumes         = db.JSON[[]Volume]
	Databases       = db.JSON[[]Database]
	DomainStates    = db.JSON[map[string]DomainState]
	ProjectDetails  = db.JSON[Details]
	Refs            = db.JSON[map[string]string]
	Object          = db.JSON[json.RawMessage]
	Settings        = db.JSON[map[string]string]
)

// DomainState is where a custom domain points, as the last sync or GO
// found it, and why.
type DomainState struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

// Host is <name>.<base>, the app's default host.
func (p Project) Host(base string) string { return p.Name + "." + base }

// Accessories are its services but the app.
func (p Project) Accessories() []string {
	var out []string
	for _, s := range p.Services.V {
		if s != p.AppService {
			out = append(out, s)
		}
	}
	return out
}

// HostNames are the container-name prefixes it owns in a generation: its
// own name (Kamal's app containers) and <name>-<service> for each
// accessory.
func (p Project) HostNames(generation int64) []string {
	names := []string{p.Name}
	for _, s := range p.Accessories() {
		names = append(names, Generation{Project: p.Name, Number: generation}.Container(s))
	}
	return names
}

// Generation is a project's Docker names in one data generation, matching
// the CLI's kamal.Names: generation 1 is the names every project had before
// generations; a restore builds g+1 beside the live one.
type Generation struct {
	Project string
	Number  int64
}

// Volume is its volume name: <name>_<volume>, or <name>.g<g>_<volume>.
func (g Generation) Volume(name string) string {
	if g.Number <= 1 {
		return g.Project + "_" + name
	}
	return g.Project + ".g" + itoa(g.Number) + "_" + name
}

// Container is an accessory's container: <name>-<service>[-g<g>].
func (g Generation) Container(service string) string {
	if g.Number <= 1 {
		return g.Project + "-" + service
	}
	return g.Project + "-" + service + "-g" + itoa(g.Number)
}

// Directory is where a volume's directory lives in its storage location.
func (g Generation) Directory(name string) string {
	if g.Number <= 1 {
		return "volumes/" + g.Project + "/" + name
	}
	return "volumes/" + g.Project + ".g" + itoa(g.Number) + "/" + name
}

// MissingSecrets are the required variables of vars that values (key →
// value) has no value for, in order.
func MissingSecrets(vars []Variable, values map[string]string) []string {
	var missing []string
	for _, v := range vars {
		if v.Required && strings.TrimSpace(values[v.Name]) == "" {
			missing = append(missing, v.Name)
		}
	}
	return missing
}

const (
	DefaultSubdomainOff      int64 = 0
	DefaultSubdomainOn       int64 = 1
	DefaultSubdomainRetiring int64 = 2
)

func DefaultSubdomainFlag(on bool) sql.NullInt64 {
	if on {
		return sql.NullInt64{Int64: DefaultSubdomainOn, Valid: true}
	}
	return sql.NullInt64{Int64: DefaultSubdomainOff, Valid: true}
}

func (p Project) HasDefaultSubdomain() bool { return p.DefaultSubdomain == DefaultSubdomainOn }
func (p Project) DefaultSubdomainRetiring() bool {
	return p.DefaultSubdomain == DefaultSubdomainRetiring
}
func (p Project) DefaultSubdomainLive() bool {
	return p.DefaultSubdomain == DefaultSubdomainOn || p.DefaultSubdomain == DefaultSubdomainRetiring
}

func (p Project) hostnames(base string, includeDefault bool) []string {
	out := []string{}
	if includeDefault && base != "" {
		out = append(out, p.Host(base))
	}
	for _, d := range p.Domains.V {
		if !contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

func (p Project) retiredDomainsByState(base string, want RetiringDomainState) []string {
	defaultHost := ""
	if base != "" {
		defaultHost = p.Host(base)
	}
	var out []string
	for d, state := range p.RetiringDomains.V {
		if state != want || d == defaultHost || contains(p.Domains.V, d) {
			continue
		}
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

// RetiringDomainNames are custom domains dropped from config that the running
// version still serves.
func (p Project) RetiringDomainNames(base string) []string {
	return p.retiredDomainsByState(base, DomainRetiring)
}

// RemovingDomainNames are custom domains the running version no longer serves
// whose DNS records still need removal.
func (p Project) RemovingDomainNames(base string) []string {
	return p.retiredDomainsByState(base, DomainRemoving)
}

// Hostnames are the hosts p's current config wants: <name>.<base> when enabled
// and base is set, then its custom domains, each once.
func (p Project) Hostnames(base string) []string {
	return p.hostnames(base, p.HasDefaultSubdomain())
}

// LiveHostnames are the hosts p's running version still holds: <name>.<base>
// while enabled or retiring and base is set, then its custom domains, then any
// retiring custom domains, each once.
func (p Project) LiveHostnames(base string) []string {
	out := p.hostnames(base, p.DefaultSubdomainLive())
	for _, d := range p.RetiringDomainNames(base) {
		if !contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// PrimaryHost is the first live hostname, or the project's name when none can
// be formed.
func (p Project) PrimaryHost(base string) string {
	if hosts := p.LiveHostnames(base); len(hosts) > 0 {
		return hosts[0]
	}
	return p.Name
}

// MarshalJSON writes an empty reason as null, as the CLI reads it.
func (s DomainState) MarshalJSON() ([]byte, error) {
	var reason *string
	if s.Reason != "" {
		reason = &s.Reason
	}
	return json.Marshal(struct {
		State  string  `json:"state"`
		Reason *string `json:"reason"`
	}{s.State, reason})
}
