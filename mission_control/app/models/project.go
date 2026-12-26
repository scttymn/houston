package models

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/scttymn/gantry/db"
)

type (
	Names          = db.JSON[[]string]
	Variables      = db.JSON[[]Variable]
	Volumes        = db.JSON[[]Volume]
	Databases      = db.JSON[[]Database]
	DomainStates   = db.JSON[map[string]DomainState]
	ProjectDetails = db.JSON[Details]
	Refs           = db.JSON[map[string]string]
	Object         = db.JSON[json.RawMessage]
	Settings       = db.JSON[map[string]string]
)

const DomainStateNotLive = "NOT LIVE"

type DomainState struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

func (p Project) Host(base string) string { return p.Name + "." + base }

func (p Project) Accessories() []string {
	var out []string
	for _, s := range p.Services.V {
		if s != p.AppService {
			out = append(out, s)
		}
	}
	return out
}

func (p Project) HostNames(generation int64) []string {
	names := []string{p.Name}
	for _, s := range p.Accessories() {
		names = append(names, Generation{Project: p.Name, Number: generation}.Container(s))
	}
	return names
}

type Generation struct {
	Project string
	Number  int64
}

func (g Generation) Volume(name string) string {
	if g.Number <= 1 {
		return g.Project + "_" + name
	}
	return g.Project + ".g" + itoa(g.Number) + "_" + name
}

func (g Generation) Container(service string) string {
	if g.Number <= 1 {
		return g.Project + "-" + service
	}
	return g.Project + "-" + service + "-g" + itoa(g.Number)
}

func (g Generation) Directory(name string) string {
	if g.Number <= 1 {
		return "volumes/" + g.Project + "/" + name
	}
	return "volumes/" + g.Project + ".g" + itoa(g.Number) + "/" + name
}

func MissingSecrets(vars []Variable, values map[string]string) []string {
	var missing []string
	for _, v := range vars {
		if v.Required && strings.TrimSpace(values[v.Name]) == "" {
			missing = append(missing, v.Name)
		}
	}
	return missing
}

func ValidDomain(d string) bool {
	if len(d) > 253 {
		return false
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !labelFormat.MatchString(l) {
			return false
		}
	}
	return true
}

func NormalizeDomain(raw string) (string, bool) {
	d := strings.TrimSpace(strings.ToLower(raw))
	return d, ValidDomain(d)
}

func (p Project) CustomDomains(base string) []string {
	out := []string{}
	defaultHost := ""
	if base != "" {
		defaultHost = p.Host(base)
	}
	for _, d := range p.Domains.V {
		if (base != "" && d == defaultHost) || contains(out, d) {
			continue
		}
		out = append(out, d)
	}
	return out
}

func (p Project) Hostnames(base string) []string {
	out := []string{}
	if p.DefaultSubdomain && base != "" {
		out = append(out, p.Host(base))
	}
	return append(out, p.CustomDomains(base)...)
}

func (p Project) PrimaryHost(base string) string {
	hosts := p.Hostnames(base)
	if len(hosts) == 0 {
		return ""
	}
	return hosts[0]
}

func (p Project) HasNotLiveDefault(base string) bool {
	return base != "" && p.DefaultSubdomain && p.DomainStates.V[p.Host(base)].State == DomainStateNotLive
}

func HostOwners(ctx context.Context, q *Queries, base string, excludeIDs ...int64) (map[string]string, error) {
	return hostOwners(ctx, q, base, false, excludeIDs...)
}

func HostOwnersExcludingPendingCopies(ctx context.Context, q *Queries, base string, excludeIDs ...int64) (map[string]string, error) {
	return hostOwners(ctx, q, base, true, excludeIDs...)
}

func hostOwners(ctx context.Context, q *Queries, base string, skipPendingCopies bool, excludeIDs ...int64) (map[string]string, error) {
	projects, err := q.Projects(ctx)
	if err != nil {
		return nil, err
	}
	owners := make(map[string]string, len(projects))
	for _, p := range projects {
		if slices.Contains(excludeIDs, p.ID) {
			continue
		}
		if skipPendingCopies {
			pending, err := q.HasPendingCopyHandover(ctx, sql.NullInt64{Int64: p.ID, Valid: true})
			if err != nil {
				return nil, err
			}
			if pending {
				continue
			}
		}
		for _, host := range p.Hostnames(base) {
			if _, exists := owners[host]; !exists {
				owners[host] = p.Name
			}
		}
	}
	return owners, nil
}

func InheritedDomains(from Project, toName, base string) ([]string, bool) {
	custom := from.CustomDomains(base)
	defaultSubdomain := from.DefaultSubdomain
	if base != "" {
		own := toName + "." + base
		if slices.Contains(custom, own) {
			defaultSubdomain = true
			filtered := make([]string, 0, len(custom)-1)
			for _, d := range custom {
				if d != own {
					filtered = append(filtered, d)
				}
			}
			custom = filtered
		}
	}
	return custom, defaultSubdomain
}

func InitialDomainStates(p Project, base string) map[string]DomainState {
	out := map[string]DomainState{}
	for _, d := range p.CustomDomains(base) {
		if !p.CloudflareAutoConfig {
			out[d] = DomainState{State: "MANUAL", Reason: "Cloudflare auto-config is off; manage DNS yourself"}
		} else {
			out[d] = DomainState{State: "AFTER FIRST GO", Reason: "pointed here once a deploy of " + p.Name + " is GO"}
		}
	}
	return out
}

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
