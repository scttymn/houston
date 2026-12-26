package models

import (
	"encoding/json"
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

func (p Project) Hostnames(base string) []string {
	out := []string{p.Host(base)}
	for _, d := range p.Domains.V {
		if !contains(out, d) {
			out = append(out, d)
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
