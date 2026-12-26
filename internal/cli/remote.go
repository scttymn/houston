package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/scttymn/houston/internal/humanize"
	"github.com/scttymn/houston/internal/server"
)

// followEvery is how often deploys show --follow asks for more. Tests shorten it.
var followEvery = 2 * time.Second

// remote is a --server command's client and project: --project, else the
// compose file's name. needProject: whether "no project" is an error.
func remote(file, projectFlag string, needProject bool, stderr io.Writer) (*server.Client, string, int) {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "houston: %v\n", err)
		return nil, "", exitFailure
	}
	cfg, err := server.Load(os.Getenv, home)
	if err != nil {
		fmt.Fprintf(stderr, "houston: %v\n", err)
		return nil, "", exitFailure
	}
	name := projectFlag
	if name == "" {
		if _, statErr := os.Stat(file); statErr == nil {
			p, ok := loadProject(file, stderr)
			if !ok {
				return nil, "", exitUsage
			}
			name = p.Name
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			fmt.Fprintf(stderr, "houston: %v\n", statErr)
			return nil, "", exitUsage
		}
	}
	if name == "" && needProject {
		fmt.Fprintf(stderr, "houston: say which project: --project <name> (or run it where %s is)\n", file)
		return nil, "", exitUsage
	}
	return server.New(cfg), name, 0
}

var statusWords = map[string]string{"queued": "QUEUED", "in_flight": "IN FLIGHT", "go": "GO", "no_go": "NO-GO", "standby": "STANDBY", "hold": "HOLD"}

func runStatus(file, projectFlag string, asJSON bool, stdout, stderr io.Writer) int {
	client, name, code := remote(file, projectFlag, false, stderr)
	if code != 0 {
		return code
	}
	ctx := context.Background()
	if asJSON {
		path := "/api/v1/projects"
		if name != "" {
			path += "/" + name
		}
		return printRaw(ctx, client, path, stdout, stderr)
	}
	if name == "" {
		// Which Houston answered, first. A server too old to say is skipped;
		// the projects request reports any real problem.
		if me, err := client.Me(ctx); err == nil && me.Version != "" {
			line := fmt.Sprintf("Houston %s at %s", me.Version, me.Server)
			if me.Updating != "" {
				line += fmt.Sprintf(" (updating to %s)", me.Updating)
			} else if me.Latest != "" {
				line += fmt.Sprintf(" (%s available)", me.Latest)
			}
			fmt.Fprintln(stdout, line)
		}
		projects, err := client.Projects(ctx)
		if err != nil {
			return remoteFailed(err, stderr)
		}
		for _, p := range projects {
			last := "never deployed"
			if d := p.LastDeploy; d != nil {
				last = fmt.Sprintf("#%d %s", d.Number, statusWords[d.Status])
			}
			fmt.Fprintf(stdout, "%-10s %-20s %-8s %-30s %s\n", statusWords[p.Status], p.Name, short(p.RunningSHA), projectHost(p), last)
		}
		return 0
	}
	p, err := client.Project(ctx, name)
	if err != nil {
		return remoteFailed(err, stderr)
	}
	fmt.Fprintf(stdout, "%s  %s\n", p.Name, statusWords[p.Status])
	fmt.Fprintf(stdout, "running   %s\n", orDash(short(p.RunningSHA)))
	if p.Host != "" {
		fmt.Fprintf(stdout, "host      %s\n", p.Host)
	}
	for _, d := range projectDomains(p) {
		line := d
		if st, ok := p.Domains[d]; ok && st.State != "" {
			line += ": " + st.State
			if st.Reason != "" {
				line += " (" + st.Reason + ")"
			}
		}
		fmt.Fprintf(stdout, "domain    %s\n", line)
	}
	rule := "Every commit to " + p.DeployRule.Branch
	if p.DeployRule.On == "tag" {
		rule = "Tags matching " + p.DeployRule.Tags
	}
	fmt.Fprintf(stdout, "deploys   %s\n", rule)
	if p.RepoURL != "" {
		fmt.Fprintf(stdout, "repo      %s (%s)\n", p.RepoURL, p.Branch)
	}
	if d := p.LastDeploy; d != nil {
		line := fmt.Sprintf("#%d %s %s", d.Number, statusWords[d.Status], short(d.SHA))
		if d.Error != "" {
			line += ": " + d.Error
		}
		fmt.Fprintf(stdout, "last      %s\n", line)
	}
	if m := p.Maintenance; m.On {
		line := fmt.Sprintf("maintenance ON since %s (%s)", maintenanceSince(m), m.By)
		if m.Message != "" {
			line += ": " + m.Message
		}
		fmt.Fprintln(stdout, line)
	}
	if c := p.CopyProposal; c != nil {
		if c.Refusal != "" {
			fmt.Fprintf(stdout, "hold      compose.yml names %s (#%d): %s\n", c.Name, c.Deploy, c.Refusal)
		} else {
			fmt.Fprintf(stdout, "hold      compose.yml names %s (#%d): houston copy --confirm %s\n", c.Name, c.Deploy, p.Name)
		}
	}
	if d := p.Deleting; d != nil {
		if d.Status == "no_go" {
			fmt.Fprintf(stdout, "deleting  NO-GO: %s; houston delete --confirm %s finishes it\n", d.Error, p.Name)
		} else {
			fmt.Fprintf(stdout, "deleting  %s (deletion %d)\n", cmp.Or(d.Step, "queued"), d.ID)
		}
	}
	if s := p.Stats; s != nil {
		fmt.Fprintf(stdout, "usage     %s\n", usageLine(s))
	}
	fmt.Fprintf(stdout, "backup    %s\n", backupLine(p.LastBackup))
	if p.BackupSchedule != "" {
		fmt.Fprintf(stdout, "schedule  %s (%s)\n", p.BackupSchedule, p.TimeZone)
	}
	var missing []string
	for _, s := range p.Secrets {
		if s.Required && !s.Set {
			missing = append(missing, s.Name)
		}
	}
	if len(missing) > 0 {
		fmt.Fprintf(stdout, "HOLD      %s %s no value\n", strings.Join(missing, ", "), map[bool]string{true: "has", false: "have"}[len(missing) == 1])
	}
	return 0
}

func runDeploys(file, projectFlag string, asJSON bool, stdout, stderr io.Writer) int {
	client, name, code := remote(file, projectFlag, true, stderr)
	if code != 0 {
		return code
	}
	ctx := context.Background()
	if asJSON {
		return printRaw(ctx, client, "/api/v1/projects/"+name+"/deploys", stdout, stderr)
	}
	deploys, err := client.Deploys(ctx, name, 1)
	if err != nil {
		return remoteFailed(err, stderr)
	}
	for _, d := range deploys {
		line := fmt.Sprintf("#%-5d %-10s %s  %s", d.Number, statusWords[d.Status], short(d.SHA), strings.TrimPrefix(strings.TrimPrefix(d.Ref, "refs/heads/"), "refs/tags/"))
		if d.Error != "" {
			line += "  " + d.Error
		}
		fmt.Fprintln(stdout, line)
	}
	return 0
}

// runDeployShow prints a deploy's steps and log; with follow, keeps printing
// new log until it's finished. The exit code is the result: 0 GO, 1 NO-GO.
func runDeployShow(file, projectFlag, number string, follow, asJSON bool, stdout, stderr io.Writer) int {
	client, name, code := remote(file, projectFlag, true, stderr)
	if code != 0 {
		return code
	}
	ctx := context.Background()
	if number == "" {
		number = "latest"
	}
	if asJSON && !follow {
		return printRaw(ctx, client, "/api/v1/projects/"+name+"/deploys/"+number, stdout, stderr)
	}
	from, waiting := 0, false
	for {
		d, err := client.Deploy(ctx, name, number, from)
		if err != nil {
			return remoteFailed(err, stderr)
		}
		number = strconv.Itoa(d.Number)
		io.WriteString(stdout, d.Log)
		from = d.LogNext
		switch d.Status {
		case "go":
			fmt.Fprintf(stdout, "GO: %s #%d serving %s\n", name, d.Number, short(d.SHA))
			return 0
		case "no_go":
			fmt.Fprintf(stdout, "NO-GO: %s #%d: %s\n", name, d.Number, d.Error)
			return exitFailure
		case "queued":
			if !waiting && follow {
				fmt.Fprintf(stderr, "#%d is queued, waiting for a runner…\n", d.Number)
				waiting = true
			}
		}
		if !follow {
			fmt.Fprintf(stdout, "%s: %s #%d at %s\n", statusWords[d.Status], name, d.Number, orDash(d.Step))
			return 0
		}
		time.Sleep(followEvery)
	}
}

func printRaw(ctx context.Context, client *server.Client, path string, stdout, stderr io.Writer) int {
	body, err := client.Raw(ctx, path)
	if err != nil {
		return remoteFailed(err, stderr)
	}
	stdout.Write(body)
	fmt.Fprintln(stdout)
	return 0
}

func remoteFailed(err error, stderr io.Writer) int {
	fmt.Fprintf(stderr, "houston: %v\n", err)
	return exitFailure
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func projectHost(p server.Project) string {
	if p.Host != "" {
		return p.Host
	}
	if len(p.Hostnames) > 0 {
		return p.Hostnames[0]
	}
	if len(p.Domains) > 0 {
		keys := make([]string, 0, len(p.Domains))
		for d := range p.Domains {
			keys = append(keys, d)
		}
		sort.Strings(keys)
		return keys[0]
	}
	return "—"
}

func projectDomains(p server.Project) []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range p.Hostnames {
		if h != "" && h != p.Host && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for d := range p.Domains {
		if d != "" && d != p.Host && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// usageLine is an app's CPU, memory and disk, with the share of a limit
// where there is one: "CPU 0.15 cores of 3 (5%) · MEM 400 MB of 1.5 GB (26%) · DISK 1.4 GB".
func usageLine(s *server.Stats) string {
	cores := func(c float64) string {
		return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(c, 'f', 2, 64), "0"), ".")
	}
	cpu := "CPU " + cores(s.CPUCores) + " cores"
	if s.CPUCores == 1 {
		cpu = "CPU 1 core"
	}
	if l := s.CPULimit; l != nil && *l > 0 {
		cpu += fmt.Sprintf(" of %s (%.0f%%)", cores(*l), 100*s.CPUCores / *l)
	}
	mem := "MEM " + humanize.Bytes(s.MemoryBytes)
	if l := s.MemoryLimit; l != nil && *l > 0 {
		mem += fmt.Sprintf(" of %s (%.0f%%)", humanize.Bytes(*l), 100*float64(s.MemoryBytes)/float64(*l))
	}
	return cpu + " · " + mem + " · DISK " + humanize.Bytes(s.DiskBytes)
}
