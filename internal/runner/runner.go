package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/scttymn/houston/internal/deploy"
	"github.com/scttymn/houston/internal/mission"
)

const ClaimWait = 25

type Mission interface {
	Claim(ctx context.Context, runner string, wait int) (mission.Job, bool, error)
	Report(ctx context.Context, d mission.Deploy, p mission.Progress) error
}

type Git interface {
	Run(ctx context.Context, dir string, env []string, args ...string) (string, error)
}

type Runner struct {
	Name      string
	Workspace string
	Mission   Mission
	Git       Git
	Deploy    func(ctx context.Context, o deploy.Options) int
	Sleep     func(ctx context.Context, d time.Duration)
	Docker    Docker
	Base      deploy.Options
}

func (r *Runner) Run(ctx context.Context) error {
	backoff := time.Second
	var swept time.Time
	for ctx.Err() == nil {
		if r.Docker != nil && time.Since(swept) >= time.Hour {
			Sweep(r.Docker, time.Now(), r.Base.Stderr)
			PruneBuildCache(r.Docker, r.Base.Stderr)
			swept = time.Now()
		}
		if _, err := r.RunOnce(ctx); err != nil {
			r.logf("%s: can't claim work: %v; trying again in %s\n", r.Name, err, backoff)
			r.Sleep(ctx, backoff)
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
	}
	return ctx.Err()
}

func (r *Runner) RunOnce(ctx context.Context) (bool, error) {
	job, ok, err := r.Mission.Claim(ctx, r.Name, ClaimWait)
	if err != nil || !ok {
		return false, err
	}
	r.logf("%s: deploy #%d of %s at %s\n", r.Name, job.Deploy.Number, job.Project.Name, job.SHA[:7])
	dir, msg := r.fetch(ctx, job)
	if msg != "" {
		r.Mission.Report(ctx, job.Deploy, mission.Progress{Log: "NO-GO: " + msg + "\n", Status: "no_go", Error: msg})
		return true, nil
	}
	file, msg := composeFile(dir, job.Project.ComposePath)
	if msg != "" {
		r.Mission.Report(ctx, job.Deploy, mission.Progress{Log: "NO-GO: " + msg + "\n", Status: "no_go", Error: msg})
		return true, nil
	}
	o := r.Base
	o.File = file
	o.Ref = job.Ref
	claimed := job.Deploy
	o.Claimed = &claimed
	o.Project = job.Project.Name
	o.RunTests = true
	r.Deploy(ctx, o)
	return true, nil
}

func composeFile(dir, composePath string) (string, string) {
	rel := filepath.FromSlash(composePath)
	if !filepath.IsLocal(rel) {
		return "", fmt.Sprintf("the compose path %q leaves the checkout; nothing was run", composePath)
	}
	path := dir
	parts := strings.Split(rel, string(filepath.Separator))
	for _, part := range parts[:len(parts)-1] {
		path = filepath.Join(path, part)
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Sprintf("the compose path %q goes through a symlink (%s); nothing was run", composePath, strings.TrimPrefix(path, dir+"/"))
		}
	}
	return filepath.Join(dir, rel), ""
}

func (r *Runner) fetch(ctx context.Context, job mission.Job) (string, string) {
	dir := filepath.Join(r.Workspace, job.Project.Name)
	os.RemoveAll(filepath.Join(r.Workspace, ".keys"))
	keys, err := os.MkdirTemp("", "houston-fetch-")
	if err != nil {
		return "", err.Error()
	}
	defer os.RemoveAll(keys)
	key := filepath.Join(keys, "deploy_key")
	knownHosts := filepath.Join(keys, "known_hosts")
	deployKey := job.Project.DeployKey
	if !strings.HasSuffix(deployKey, "\n") {
		deployKey += "\n"
	}
	for path, data := range map[string]string{key: deployKey, knownHosts: strings.Join(job.KnownHosts, "\n") + "\n"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			return "", err.Error()
		}
		os.Chmod(path, 0o600)
	}
	env := append(append([]string{}, r.Base.Environ...),
		"GIT_SSH_COMMAND=ssh -i "+key+" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=yes -o UserKnownHostsFile="+knownHosts,
		"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=ssh:https")

	steps := [][]string{
		{"fetch", "--depth", "1", "--no-tags", "--", job.Project.RepoURL, job.SHA},
		{"checkout", "--force", "--detach", job.SHA},
		{"clean", "-ffdxq"},
		{"update-ref", job.Ref, job.SHA},
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err.Error()
		}
		steps = append([][]string{{"init", "-q"}}, steps...)
	}
	for _, args := range steps {
		if out, err := r.Git.Run(ctx, dir, env, args...); err != nil {
			return "", fmt.Sprintf("couldn't fetch %s (git %s): %s", job.SHA[:7], args[0], firstLine(out, err))
		}
	}
	head, err := r.Git.Run(ctx, dir, env, "rev-parse", "HEAD")
	if head = strings.TrimSpace(head); err != nil || head != job.SHA {
		return "", fmt.Sprintf("the checkout is at %q, not the claimed commit %s; nothing was run", firstLine(head, err), job.SHA)
	}
	return dir, ""
}

func firstLine(out string, err error) string {
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return err.Error()
}

func (r *Runner) logf(format string, args ...any) {
	if w := r.Base.Stderr; w != nil {
		fmt.Fprintf(w, format, args...)
	}
}

func Sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

type Docker interface {
	Output(args ...string) ([]byte, error)
}

var testProject = regexp.MustCompile(`-test-[0-9a-f]{8}$`)

const StaleAfter = 2 * time.Hour

func Sweep(d Docker, now time.Time, log io.Writer) {
	out, err := d.Output("compose", "ls", "--all", "--format", "json")
	if err != nil {
		fmt.Fprintf(log, "houston runner: can't list compose projects to sweep: %v\n", err)
		return
	}
	var projects []struct{ Name string }
	if err := json.Unmarshal(out, &projects); err != nil {
		fmt.Fprintf(log, "houston runner: can't read docker compose ls: %v\n", err)
		return
	}
	for _, p := range projects {
		if !testProject.MatchString(p.Name) || !allOlderThan(d, p.Name, now.Add(-StaleAfter)) {
			continue
		}
		if _, err := d.Output("compose", "-p", p.Name, "down", "-v", "--rmi", "local", "--remove-orphans"); err != nil {
			fmt.Fprintf(log, "houston runner: couldn't remove stale test project %s: %v\n", p.Name, err)
			continue
		}
		fmt.Fprintf(log, "houston runner: removed %s, a test project left behind over %s ago\n", p.Name, StaleAfter)
	}
}

func allOlderThan(d Docker, project string, cutoff time.Time) bool {
	out, err := d.Output("ps", "-a", "--filter", "label=com.docker.compose.project="+project, "--format", "{{.CreatedAt}}")
	if err != nil {
		return false
	}
	text := strings.TrimSpace(string(out))
	if text == "" {
		return false
	}
	for _, c := range strings.Split(text, "\n") {
		t, err := time.Parse("2006-01-02 15:04:05 -0700 MST", strings.TrimSpace(c))
		if err != nil || t.After(cutoff) {
			return false
		}
	}
	return true
}

const BuildCacheLimit = "5GB"

var totalReclaimed = regexp.MustCompile(`(?m)^Total:\s*(\S+)`)

func PruneBuildCache(d Docker, log io.Writer) {
	out, err := d.Output("builder", "prune", "--force", "--max-used-space", BuildCacheLimit)
	if err != nil && strings.Contains(err.Error()+string(out), "unknown flag") {
		out, err = d.Output("builder", "prune", "--force", "--keep-storage", BuildCacheLimit)
	}
	if err != nil {
		fmt.Fprintf(log, "houston runner: can't prune the build cache: %v\n", err)
		return
	}
	if m := totalReclaimed.FindSubmatch(out); m != nil && string(m[1]) != "0B" {
		fmt.Fprintf(log, "houston runner: freed %s of build cache (keeping up to %s)\n", m[1], BuildCacheLimit)
	}
}
