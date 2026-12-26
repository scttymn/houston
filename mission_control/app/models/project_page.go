package models

import (
	"context"
	"regexp"
	"strings"
)

var repoHosts = map[string]string{"github.com": "GitHub", "gitlab.com": "GitLab", "codeberg.org": "Codeberg", "bitbucket.org": "Bitbucket"}

var repoWordsParts = regexp.MustCompile(`^(?:[a-z+]+://)?(?:[^@/]+@)?([^:/]+)(?::\d+)?[:/](.+?)(?:\.git)?/?$`)

func (p Project) RepoWords() string {
	if p.RepoUrl == "" {
		return ""
	}
	m := repoWordsParts.FindStringSubmatch(p.RepoUrl)
	if m == nil {
		return p.RepoUrl
	}
	host := m[1]
	if name, ok := repoHosts[host]; ok {
		host = name
	}
	return host + " · " + m[2]
}

func (p Project) ResourcesWords() string {
	d := p.Details.V
	var parts []string
	if d.CPUs != "" {
		unit := "CPUs"
		if d.CPUs == "1" {
			unit = "CPU"
		}
		parts = append(parts, d.CPUs+" "+unit)
	}
	if d.Memory != "" {
		parts = append(parts, d.Memory)
	}
	return strings.Join(parts, " · ")
}

func NameRefusal(ctx context.Context, q *Queries, name string) (string, error) {
	if !ValidName(name) {
		return name + " can't be a project's name", nil
	}
	taken, err := q.ProjectExists(ctx, name)
	if err != nil || !taken {
		return "", err
	}
	return name + " is another project", nil
}

func (p Project) HasVariable(key string) bool {
	for _, v := range p.Variables.V {
		if v.Name == key {
			return true
		}
	}
	return false
}
