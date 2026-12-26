// Package deploy is houston deploy on a Houston server: from a clean checkout
// of the project to the new version serving at <name>.<base>, with Mission
// Control told every step. See docs/plans/deploy-path.md, Batch 4.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/scttymn/houston/internal/humanize"
	"github.com/scttymn/houston/internal/kamal"
	"github.com/scttymn/houston/internal/mission"
	"github.com/scttymn/houston/internal/project"
)

// KamalImage is the Kamal houston deploy runs, pinned (spike: Kamal 2.12.0).
const KamalImage = "ghcr.io/basecamp/kamal:v2.12.0@sha256:7b5be276aa17bbe122887f6a1ff12865f4848111989699b9786083be95d98415"

const (
	DefaultTimeout = 30 * time.Minute
	// A restore puts a whole snapshot back and snapshots again: hours for a
	// big database, not minutes (docs/plans/restore.md, Batch 6).
	RestoreTimeout = 4 * time.Hour
	HeartbeatEvery = 15 * time.Second
	FenceAfter     = 60 * time.Second
	// StaleAfter is how long Mission Control waits without a word, counted
	// from the last heartbeat it took, before another runner may take the
	// deploy over (models.StaleAfter). A GO after the switch is retried
	// this long from finish. A stale row still accepts reports until a
	// later claim finishes it.
	StaleAfter = 2 * time.Minute
)

// Exit codes, as the rest of the CLI uses them.
const (
	exitFailure = 1 // the deploy didn't happen or didn't finish
	exitUsage   = 2 // the checkout or compose file can't be deployed as it is
)

type Docker interface {
	Output(args ...string) ([]byte, error)
	Stream(ctx context.Context, dir string, env []string, out io.Writer, args ...string) (int, error)
}

type Git interface {
	Output(dir string, args ...string) (string, error)
}

// Exec runs a program other than docker (houston test, for step 00).
type Exec interface {
	Stream(ctx context.Context, dir string, env []string, out io.Writer, name string, args ...string) (int, error)
}

type Mission interface {
	Sync(ctx context.Context, req mission.SyncRequest) (mission.SyncResult, error)
	Secret(ctx context.Context, project, key string) (string, bool, error)
	StartDeploy(ctx context.Context, project, sha, ref string, defaultSubdomain bool, domains []string) (mission.Deploy, error)
	Report(ctx context.Context, d mission.Deploy, p mission.Progress) error
	Snapshot(ctx context.Context, d mission.Deploy) (mission.Snapshot, error)
	SnapshotStatus(ctx context.Context, d mission.Deploy) (mission.Snapshot, error)
	RestoreData(ctx context.Context, d mission.Deploy) (mission.Snapshot, error)
	RestoreDataStatus(ctx context.Context, d mission.Deploy) (mission.Snapshot, error)
	CopyData(ctx context.Context, d mission.Deploy) (mission.Snapshot, error)
	CopyDataStatus(ctx context.Context, d mission.Deploy) (mission.Snapshot, error)
	Handover(ctx context.Context, d mission.Deploy) ([]string, error)
}

type Options struct {
	File    string    // the project's compose file, in a clean checkout
	Ref     string    // what's being deployed; default: the checked-out branch
	Arch    string    // the server's architecture, for Kamal's builder.arch
	SSHDir  string    // the houston user's ~/.ssh, mounted into Kamal's container
	Environ []string  // the environment for docker; secrets are added to it
	Stdout  io.Writer // step output, as it happens
	Stderr  io.Writer

	Timeout        time.Duration // the whole deploy; zero: DefaultTimeout
	HeartbeatEvery time.Duration // zero: HeartbeatEvery
	FenceAfter     time.Duration // zero: FenceAfter
	StaleAfter     time.Duration // GO retry window after the switch; zero: StaleAfter

	// Claimed is a deploy houston runner already claimed: it isn't started
	// again, and every failure finishes it NO-GO.
	Claimed *mission.Deploy
	// Project is the claimed job's project: a compose.yml naming another
	// is refused before anything is synced or built.
	Project string
	// RunTests runs x-houston.commands.test first (step 00) with Houston.
	RunTests bool
	// Fresh builds without Docker's layer cache (houston rebuild on the
	// server; a claimed rebuild says so itself): docs/plans/rebuild.md.
	Fresh   bool
	Houston string // this binary, for houston test
	// SnapshotEvery: how often a run in Mission Control (a snapshot, a
	// restore's data) is checked, and a must-arrive report retried; zero: 2 s.
	SnapshotEvery time.Duration
}

type Deps struct {
	Docker  Docker
	Git     Git
	Mission Mission
	Exec    Exec
	// HTTP fetches the new version's pages and files through their public
	// addresses once it serves, filling Cloudflare's cache (the Warm-up
	// step: docs/plans/warm-up.md). Nil: no warm-up.
	HTTP *http.Client
}

// Run deploys and returns the exit code.
func Run(ctx context.Context, o Options, d Deps) int {
	// Before the run proper, a failure is only printed, unless the deploy
	// was claimed: then it's finished NO-GO, so it doesn't sit in flight
	// until it goes stale.
	early := func(code int, printed, msg string) int {
		fmt.Fprint(o.Stderr, printed)
		if o.Claimed != nil {
			r := &reporter{ctx: ctx, mission: d.Mission, deploy: *o.Claimed, out: o.Stdout, cancel: func(error) {}, lastOK: time.Now(), fenceAfter: FenceAfter}
			r.logf("NO-GO: %s\n", msg)
			r.finish("no_go", msg)
		}
		return code
	}
	p, err := project.Load(o.File)
	if err != nil {
		return early(exitUsage, err.Error(), strings.TrimSpace(err.Error()))
	}
	if o.Project != "" && p.Name != o.Project {
		// A new name is a new app (docs/plans/copy-project.md): the claimed
		// deploy holds, offering the copy; the old version keeps serving.
		msg := fmt.Sprintf("compose.yml names %q, not %q: copy %s to it in Mission Control (houston copy --confirm %s), or change name: back; nothing was synced or built",
			p.Name, o.Project, o.Project, o.Project)
		fmt.Fprint(o.Stderr, "houston deploy: "+msg+"\n")
		if o.Claimed != nil {
			r := &reporter{ctx: ctx, mission: d.Mission, deploy: *o.Claimed, out: o.Stdout, cancel: func(error) {}, lastOK: time.Now(), fenceAfter: FenceAfter}
			r.logf("HOLD: %s\n", msg)
			r.send(mission.Progress{Status: "hold", Error: msg, ProposedName: p.Name})
		}
		return exitUsage
	}
	abs, err := filepath.Abs(o.File)
	if err != nil {
		return early(exitUsage, fmt.Sprintf("houston deploy: %v\n", err), err.Error())
	}
	dir := filepath.Dir(abs)
	restore := o.Claimed != nil && o.Claimed.Restore()
	sha, ref, err := checkRef(d.Git, dir, o.Ref, p.Houston.Deploy, restore)
	if err != nil {
		return early(exitUsage, fmt.Sprintf("houston deploy: %v\n", err), err.Error())
	}

	req := mission.RequestFor(p)
	if restore {
		req.RestoreDeploy, req.DeployToken = o.Claimed.ID, o.Claimed.Token
	} else if o.Claimed != nil {
		// Mission Control checks the claimed deploy is this project's.
		req.ClaimedDeploy, req.DeployToken = o.Claimed.ID, o.Claimed.Token
	}
	if serving, known := routed(d.Docker, p.Name); known {
		req.ServingGeneration, req.ServingSHA = serving.generation, serving.sha
	}
	synced, err := d.Mission.Sync(ctx, req)
	if err != nil {
		var hold *mission.HoldError
		var msg string
		switch {
		case errors.As(err, &hold):
			msg = fmt.Sprintf("HOLD: %s %s no value; set it on the project's page in Mission Control (or houston secrets set %s --project %s), then deploy again",
				strings.Join(hold.Missing, ", "), map[bool]string{true: "has", false: "have"}[len(hold.Missing) == 1], hold.Missing[0], p.Name)
		case errors.Is(err, mission.ErrUnauthorized):
			msg = "Mission Control refused the runner token (HOUSTON_TOKEN, or ~/.config/houston/runner-token)"
		default:
			msg = err.Error()
		}
		return early(exitFailure, "houston deploy: "+msg+"\n", msg)
	}
	target := kamal.Target{BaseDomain: strings.TrimPrefix(synced.Host, p.Name+"."), Arch: o.Arch, Generation: synced.Generation}
	if restore {
		// A restore builds the next generation; sync reports the serving one.
		target.Generation = o.Claimed.Generation
	}
	if o.Claimed != nil && o.Claimed.IsCopy() {
		target.ExcludeHosts, target.ExtraHosts = o.Claimed.Copy.ExcludeHosts, []string{o.Claimed.Copy.Placeholder}
	}
	config, err := kamal.Config(p, target)
	if err != nil {
		return early(exitUsage, err.Error(), strings.TrimSpace(err.Error()))
	}
	secretsFile, err := kamal.SecretsFile(p)
	if err != nil {
		return early(exitUsage, err.Error(), strings.TrimSpace(err.Error()))
	}

	var dep mission.Deploy
	if o.Claimed != nil {
		dep = *o.Claimed
	} else if dep, err = d.Mission.StartDeploy(ctx, p.Name, sha, ref, p.Houston.DefaultSubdomain, p.Houston.Domains); err != nil {
		fmt.Fprintf(o.Stderr, "houston deploy: %v\n", err)
		return exitFailure
	}
	// Every docker command runs under runCtx. It ends when the deadline
	// passes, when the deploy is taken over, or when Mission Control has been
	// unreachable for FenceAfter (see stop). Reports use ctx, so the final one
	// still goes out after a timeout.
	timeout, every, fence := orDefault(o.Timeout, DefaultTimeout), orDefault(o.HeartbeatEvery, HeartbeatEvery), orDefault(o.FenceAfter, FenceAfter)
	if restore {
		timeout = orDefault(o.Timeout, RestoreTimeout)
	}
	deadlineCtx, cancelDeadline := context.WithTimeout(ctx, timeout)
	defer cancelDeadline()
	runCtx, cancel := context.WithCancelCause(deadlineCtx)
	defer cancel(nil)

	r := &run{ctx: runCtx, o: o, d: d, p: p, generation: target.Generation, dir: dir, file: abs, sha: sha, config: config, secretsFile: secretsFile, timeout: timeout,
		hosts:    kamal.Hosts(p, target),
		image:    "127.0.0.1:5000/" + p.Name + ":" + sha,
		kamalDir: filepath.Join(dir, ".houston", "kamal"),
		report: &reporter{ctx: ctx, mission: d.Mission, deploy: dep, out: o.Stdout, fenceAfter: fence, staleAfter: orDefault(o.StaleAfter, StaleAfter),
			cancel: cancel, lastOK: time.Now(), retryEvery: orDefault(o.SnapshotEvery, 2*time.Second)}}
	stopHeartbeat := r.report.heartbeat(every)
	defer stopHeartbeat()
	if restore {
		r.report.logf("Restore #%d of %s: %s (%s), into data generation %d (deadline %s)\n", dep.Number, p.Name, sha[:7], ref, target.Generation, timeout)
	} else {
		r.report.logf("Deploy #%d of %s: %s (%s)\n", dep.Number, p.Name, sha[:7], ref)
	}
	if dep.TookOver == dep.Number && dep.Number > 0 {
		r.report.logf("The earlier claim of deploy #%d had gone silent.\n", dep.Number)
	} else if dep.TookOver > 0 {
		r.report.logf("Took over deploy #%d, which had gone silent.\n", dep.TookOver)
	}
	domains := make([]string, 0, len(synced.Domains))
	for d := range synced.Domains {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	for _, d := range domains {
		if st := synced.Domains[d]; st.State != "DNS OK" && st.State != "WILDCARD" {
			if st.Reason != "" {
				r.report.logf("%s: %s (%s)\n", d, st.State, st.Reason)
			} else {
				r.report.logf("%s: %s\n", d, st.State)
			}
		}
	}
	if restore {
		return r.restore()
	}
	return r.deploy(dep.TookOver > 0)
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

// serving is the app kamal-proxy routes a project to: its data generation
// (0: nothing routed) and its commit.
type serving struct {
	generation int
	sha        string
}

// routed reads what kamal-proxy routes the project to: the target container
// of its <name>-web service, that container's houston.generation label
// (none: generation 1), and the commit in its name (<name>-web-<sha>).
// What serves is what the proxy routes to, not what runs: a switch killed
// midway can leave the new version running, unrouted. known is false when
// Docker or the proxy can't say.
func routed(docker Docker, name string) (s serving, known bool) {
	out, err := docker.Output("exec", "kamal-proxy", "kamal-proxy", "list")
	if err != nil {
		return serving{}, false
	}
	// Service  Host  Path  Target  State  TLS, colored even without a terminal.
	target := ""
	for _, line := range strings.Split(ansi.ReplaceAllString(string(out), ""), "\n") {
		if f := strings.Fields(line); len(f) >= 4 && f[0] == name+"-web" {
			target, _, _ = strings.Cut(f[3], ":")
		}
	}
	if target == "" {
		return serving{}, true
	}
	inspected, err := docker.Output("inspect", "-f", `{{index .Config.Labels "`+kamal.GenerationLabel+`"}}|{{.Name}}`, target)
	if err != nil {
		return serving{}, false
	}
	label, container, _ := strings.Cut(strings.TrimSpace(string(inspected)), "|")
	s.generation = 1
	if label != "" {
		if s.generation, err = strconv.Atoi(label); err != nil {
			return serving{}, false
		}
	}
	if sha, ok := strings.CutPrefix(strings.TrimPrefix(container, "/"), name+"-web-"); ok && len(sha) >= 40 {
		s.sha = sha[:40] // a replaced one is <sha>_replaced_<hex>
	}
	return s, true
}

// checkRef returns the commit and ref to deploy, or why they can't be: the
// worktree must be clean, the ref must be the checked-out commit, and the
// project's deploy rule must allow it.
// A restore's commit is any the project had, so its deploy rule isn't checked.
func checkRef(g Git, dir, ref string, rule project.Deploy, restore bool) (sha, fullRef string, err error) {
	status, err := g.Output(dir, "status", "--porcelain")
	if err != nil {
		return "", "", fmt.Errorf("can't read the checkout's git status: %v", err)
	}
	if strings.TrimSpace(status) != "" {
		return "", "", errors.New("the checkout has uncommitted changes; houston deploy builds exactly what's committed")
	}
	head, err := g.Output(dir, "rev-parse", "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("can't read the checked-out commit: %v", err)
	}
	head = strings.TrimSpace(head)
	if ref == "" {
		branch, _ := g.Output(dir, "symbolic-ref", "-q", "HEAD")
		if ref = strings.TrimSpace(branch); ref == "" {
			return "", "", errors.New("HEAD is detached; say what's being deployed with --ref refs/heads/<branch> or refs/tags/<tag>")
		}
	}
	at, err := g.Output(dir, "rev-parse", "--verify", "-q", ref+"^{commit}")
	if err != nil || strings.TrimSpace(at) != head {
		return "", "", fmt.Errorf("%s isn't the checked-out commit (%s)", ref, head)
	}

	if restore {
		return head, ref, nil
	}
	on, branch, tags := rule.On, rule.Branch, rule.Tags
	if on == "" {
		on = "commit"
	}
	if branch == "" {
		branch = "main"
	}
	if tags == "" {
		tags = "v*"
	}
	switch on {
	case "tag":
		tag, isTag := strings.CutPrefix(ref, "refs/tags/")
		if ok, _ := path.Match(tags, tag); !isTag || !ok {
			return "", "", fmt.Errorf("x-houston.deploy deploys tags matching %s; %s isn't one", tags, ref)
		}
	default:
		if ref != "refs/heads/"+branch {
			return "", "", fmt.Errorf("x-houston.deploy deploys branch %s; %s isn't it", branch, ref)
		}
	}
	return head, ref, nil
}

// run is one started deploy: every failure from here on is reported.
type run struct {
	ctx         context.Context
	o           Options
	d           Deps
	p           *project.Project
	generation  int // the data generation: sync's for a deploy, the claim's (g+1) for a restore
	dir         string
	file        string // the compose file, absolute
	sha         string
	image       string
	kamalDir    string
	config      []byte
	secretsFile []byte
	timeout     time.Duration
	kamalEnv    []string // Environ plus HOUSTON_S_<NAME>=<carrier>
	kamalArgs   []string // -e HOUSTON_S_<NAME> for each
	appEnv      map[string]string
	hosts       []string // the hosts the new version serves, to warm up
	report      *reporter
}

func (r *run) deploy(tookOver bool) int {
	if r.o.RunTests && r.p.Houston.Commands.Test != "" {
		r.report.step("Test")
		args := []string{"-f", r.file, "test"}
		if r.fresh() {
			args = append(args, "--no-cache")
		}
		code, err := r.d.Exec.Stream(r.ctx, r.dir, nil, r.report, r.o.Houston, args...)
		if err != nil || code != 0 {
			return r.fail(fmt.Sprintf("tests failed (exit %d%s); the old version keeps serving", code, errText(err)))
		}
	}

	r.report.step("Secrets")
	if msg := r.secrets(); msg != "" {
		return r.fail(msg)
	}
	if err := r.writeKamalFiles(); err != nil {
		return r.fail(fmt.Sprintf("can't write .houston/kamal: %v", err))
	}
	if tookOver {
		r.report.logf("Releasing Kamal's deploy lock, left by the silent deploy.\n")
		if code, err := r.kamal("lock", "release", "--version", r.sha); err != nil || code != 0 {
			r.report.logf("kamal lock release: exit %d %v\n", code, errText(err))
		}
	}

	r.report.step("Build")
	if msg := r.build(); msg != "" {
		return r.fail(msg)
	}

	// After the long build, before anything touches the data: the accessories
	// may reboot (a new Postgres image) and the release hook migrates.
	r.report.step("Snapshot")
	if code, stopped := r.snapshot(); stopped {
		return code
	}

	if len(r.p.Compose.Services) > 1 {
		r.report.step("Accessories")
		if code, err := r.kamal("accessory", "boot", "all", "--version", r.sha); err != nil || code != 0 {
			return r.fail(fmt.Sprintf("the accessories didn't boot (exit %d%s)", code, errText(err)))
		}
		if msg := r.rebootChangedAccessories(); msg != "" {
			return r.fail(msg)
		}
	}

	if copy := r.report.deploy.Copy; r.report.deploy.IsCopy() {
		r.report.step("Copy data")
		s, err := r.await(r.d.Mission.CopyData, r.d.Mission.CopyDataStatus, "the copy's data")
		switch {
		case errors.Is(err, errDeadline):
			return r.noGo(fmt.Sprintf("the copy of %s's data didn't finish before the deploy's deadline; %s keeps serving", copy.From, copy.From))
		case errors.Is(err, errStopped):
			return r.stop()
		case err != nil:
			return r.fail(fmt.Sprintf("the copy of %s's data failed: %v; %s keeps serving", copy.From, err, copy.From))
		case s.Status == "skipped":
			r.report.logf("no data to copy: %s\n", s.Error)
		default:
			r.report.logf("ok  data copied from %s\n", copy.From)
		}
	}

	if hook := r.p.Houston.Hooks.Release; hook != "" {
		r.report.step("Release")
		if msg := r.release(hook); msg != "" {
			return r.fail(msg)
		}
	}

	r.report.step("Deploy")
	if code, err := r.kamalDeploy(); err != nil || code != 0 {
		return r.fail(fmt.Sprintf("kamal deploy failed (exit %d%s); the old version keeps serving", code, errText(err)))
	}

	// Traffic is on the new version. Tell Mission Control now, with
	// retries: a lost GO or a fence after this must not leave the deploy
	// in flight, then abandoned NO-GO, while the new version serves.
	if !r.report.stepConfirmed("Clean up") {
		r.report.logf("Mission Control didn't confirm the switch; the GO report will say so.\n")
	}

	// A copy's app passed its health check: the hosts it shares with the old
	// project move to it, with no failed request (Mission Control does it).
	if copy := r.report.deploy.Copy; r.report.deploy.IsCopy() {
		r.report.step("Handover")
		moved, err := r.d.Mission.Handover(r.ctx, r.report.deploy)
		if errors.Is(err, mission.ErrTakenOver) {
			r.report.cancel(errTakenOver)
			return r.stop()
		}
		if err != nil {
			return r.fail(fmt.Sprintf("the handover failed: %v; %s keeps serving its hosts", err, copy.From))
		}
		r.hosts = append(r.hosts, moved...)
		if len(moved) > 0 {
			r.report.logf("ok  handed over: %s\n", strings.Join(moved, ", "))
		} else {
			r.report.logf("ok  no hosts to hand over\n")
		}
	}

	if hook := r.p.Houston.Hooks.PostDeploy; hook != "" {
		if r.ctx.Err() != nil {
			r.report.logf("post_deploy hook didn't run: the run ended after the switch\n")
		} else {
			r.report.step("Post-deploy")
			code, err := r.d.Docker.Stream(r.ctx, r.dir, nil, r.report, "exec", r.p.Name+"-web-"+r.sha, "sh", "-c", hook)
			if err != nil || code != 0 {
				if r.ctx.Err() != nil {
					r.report.logf("post_deploy hook was stopped; the deploy stands\n")
				} else {
					r.report.logf("post_deploy hook failed (exit %d%s); the deploy stands\n", code, errText(err))
				}
			}
		}
	}

	if r.d.HTTP != nil && r.ctx.Err() == nil {
		r.report.step("Warm-up")
		warmUp(r.ctx, r.d.HTTP, r.hosts, r.report.logf)
	}

	if r.ctx.Err() != nil {
		if errors.Is(context.Cause(r.ctx), errTakenOver) {
			return r.stop()
		}
		// Already serving: don't report NO-GO or release Kamal's lock.
		r.capProxy()
		note := r.afterSwitchNote()
		r.report.logf("GO: %s is serving %s (%s)\n", r.p.Name, r.sha[:7], note)
		if !r.report.finish("go", note) {
			r.report.logf("Mission Control didn't confirm the GO; the new version is serving\n")
		}
		return 0
	}
	r.capProxy()
	r.report.logf("GO: %s is serving %s\n", r.p.Name, r.sha[:7])
	if !r.report.finish("go", "") {
		r.report.logf("Mission Control didn't confirm the GO; the new version is serving\n")
	}
	return 0
}

// capProxy gives kamal-proxy a quarter of the server's cores, at least one,
// as the installer gives the tunnel (docs/plans/tunnel-cpus.md). Kamal
// starts the proxy, with no limit, and overloaded it spins on what it can't
// pass, taking the machine from every other app. A deploy sets it each time,
// so a proxy Kamal has just started has it too. docker update changes a
// running container's limit without restarting it. It's the deploy's last
// care, not its condition: what goes wrong is said, and the deploy stands.
func (r *run) capProxy() {
	out, err := r.d.Docker.Output("info", "--format", "{{.NCPU}}")
	cores, convErr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || convErr != nil || cores < 1 {
		r.report.logf("couldn't set kamal-proxy's share of the cores: docker info didn't say the server's (%q%s)\n", strings.TrimSpace(string(out)), errText(err))
		return
	}
	if _, err := r.d.Docker.Output("update", "--cpus", strconv.Itoa(max(1, cores/4)), "kamal-proxy"); err != nil {
		r.report.logf("couldn't set kamal-proxy's share of the cores%s\n", errText(err))
	}
}

// snapshot asks Mission Control for the pre-deploy snapshot of the version
// that's serving, and waits for it. stopped: the deploy ends here, with code.
func (r *run) snapshot() (code int, stopped bool) {
	s, err := r.await(r.d.Mission.Snapshot, r.d.Mission.SnapshotStatus, "the snapshot")
	switch {
	case errors.Is(err, errDeadline):
		return r.noGo("the pre-deploy snapshot didn't finish before the deploy's deadline; the old version keeps serving"), true
	case errors.Is(err, errStopped):
		return r.stop(), true
	case err != nil:
		return r.fail(fmt.Sprintf("pre-deploy snapshot failed: %v; the old version keeps serving", err)), true
	case s.Status == "skipped":
		r.report.logf("no snapshot: %s\n", s.Error)
	default:
		r.logSnapshot(s)
	}
	return 0, false
}

func (r *run) logSnapshot(s mission.Snapshot) {
	r.report.logf("ok  snapshot %s · kind:deploy sha:%s · %s\n", first(s.SnapshotID, 8), first(s.SHA, 7), humanize.Bytes(s.Bytes))
}

var (
	errDeadline = errors.New("the deadline passed")
	errStopped  = errors.New("stopped")
)

// await starts one of the deploy's runs in Mission Control (a snapshot, a
// restore's data) and checks on it until it's go or skipped. The error is
// why not: its NO-GO, errDeadline, errStopped (taken over, which a 409 also
// means, or lost touch), or Mission Control refusing to start it.
func (r *run) await(start, status func(context.Context, mission.Deploy) (mission.Snapshot, error), what string) (mission.Snapshot, error) {
	s, err := start(r.ctx, r.report.deploy)
	for {
		switch {
		case r.ctx.Err() != nil && errors.Is(context.Cause(r.ctx), context.DeadlineExceeded):
			return s, errDeadline
		case r.ctx.Err() != nil:
			return s, errStopped
		case errors.Is(err, mission.ErrTakenOver):
			// No longer this runner's deploy: stop, touching nothing more.
			r.report.cancel(errTakenOver)
			return s, errStopped
		case err != nil && s.ID == 0:
			return s, err
		case err != nil:
			r.report.logf("checking %s: %v\n", what, err) // a blip: keep checking until the deadline
		case s.Status == "go" || s.Status == "skipped":
			return s, nil
		case s.Status == "no_go":
			return s, errors.New(s.Error)
		}
		select {
		case <-r.ctx.Done():
		case <-time.After(orDefault(r.o.SnapshotEvery, 2*time.Second)):
			id := s.ID
			s, err = status(r.ctx, r.report.deploy)
			if s.ID == 0 {
				s.ID = id
			}
		}
	}
}

func first(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// fresh: a rebuild, asked for here or by the claimed deploy.
func (r *run) fresh() bool { return r.o.Fresh || (r.o.Claimed != nil && r.o.Claimed.Fresh) }

// build builds the app's image at the commit and pushes it to Houston's
// registry. Returns why it couldn't.
func (r *run) build() string {
	// Only the checkout: a context or Dockerfile resolving outside it
	// (a symlink to the runner's files) builds nothing.
	context, dockerfile, err := r.p.BuildPaths(r.dir)
	if err != nil {
		return err.Error()
	}
	// Kamal only deploys images labelled service=<name> (its own builder
	// adds the label; Houston builds the image itself).
	args := []string{"build", "--target", "production", "--label", "service=" + r.p.Name, "-t", r.image, "-f", dockerfile, context}
	if r.fresh() {
		// Every step again: Docker's layer cache doesn't know the machine
		// changed (a VM's CPU, say). BuildKit's cache mounts are kept.
		args = slices.Insert(args, 1, "--no-cache")
	}
	if msg := r.docker("the image didn't build", args...); msg != "" {
		return msg
	}
	if msg := r.docker("couldn't push the image to Houston's registry", "push", r.image); msg != "" {
		return msg
	}
	return ""
}

// secrets fetches every value, resolves the composites, and prepares what
// the Kamal container gets. Returns why it can't, without any value in it.
func (r *run) secrets() string {
	var fetchErr error
	lookup := func(name string) (string, bool) {
		v, ok, err := r.d.Mission.Secret(r.ctx, r.p.Name, name)
		if err != nil && fetchErr == nil {
			fetchErr = fmt.Errorf("can't read %s from Mission Control: %w", name, err)
		}
		return v, ok
	}
	values, err := kamal.ResolveSecrets(r.p, r.generation, lookup)
	if fetchErr != nil {
		return fetchErr.Error()
	}
	if err != nil {
		return fmt.Sprintf("a secret can't be resolved: %v", err)
	}
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	r.kamalEnv = append([]string{}, r.o.Environ...)
	for _, name := range names {
		carrier, err := kamal.CarrierValue(values[name])
		if err != nil {
			return fmt.Sprintf("the value of %s can't be deployed: %v", name, err)
		}
		r.kamalEnv = append(r.kamalEnv, "HOUSTON_S_"+name+"="+carrier)
		r.kamalArgs = append(r.kamalArgs, "-e", "HOUSTON_S_"+name)
	}
	r.report.hide(values)
	if r.appEnv, err = kamal.AppEnv(r.p, r.generation, values); err != nil {
		return err.Error()
	}
	return ""
}

func (r *run) writeKamalFiles() error {
	// .houston/ ignores itself (as houston dev leaves it), so the next deploy
	// doesn't find the checkout dirty.
	houston, err := project.GeneratedDir(r.dir)
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(houston, ".gitignore"), []byte("*\n"), 0o644); err != nil {
		return err
	}
	// Kamal's working directory holds only what's generated here: Kamal runs
	// hooks from .kamal/hooks and reads .kamal/secrets-common, so anything a
	// repo commits under .houston/kamal goes first. (RemoveAll removes a
	// symlink, not what it points at.)
	if err := os.RemoveAll(filepath.Join(houston, "kamal")); err != nil {
		return err
	}
	for _, sub := range [][]string{{"kamal"}, {"kamal", "config"}, {"kamal", ".kamal"}} {
		d, err := project.GeneratedDir(r.dir, sub...)
		if err != nil {
			return err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
	}
	if err := writePrivate(filepath.Join(r.kamalDir, "config", "deploy.yml"), r.config); err != nil {
		return err
	}
	return writePrivate(filepath.Join(r.kamalDir, ".kamal", "secrets"), r.secretsFile)
}

func writePrivate(path string, data []byte) error { return writeFile(path, data, 0o600) }

// writeFile replaces path with a new file, never writing through whatever
// was there: a symlink the repo committed is removed, not followed.
func writeFile(path string, data []byte, mode os.FileMode) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// release runs the release hook in a one-off container of the new image,
// with the app's environment and volumes, before any traffic moves.
func (r *run) release(hook string) string {
	// Outside the checkout, readable only by us, and removed when the hook
	// ends: a crash doesn't leave the app's secrets in the working tree.
	f, err := os.CreateTemp("", "houston-release-*.env")
	if err != nil {
		return fmt.Sprintf("can't write the release hook's environment: %v", err)
	}
	f.Close()
	envFile := f.Name()
	defer os.Remove(envFile)
	var b strings.Builder
	keys := make([]string, 0, len(r.appEnv))
	for k := range r.appEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString(k + "=" + r.appEnv[k] + "\n")
	}
	if err := writePrivate(envFile, []byte(b.String())); err != nil {
		return fmt.Sprintf("can't write the release hook's environment: %v", err)
	}

	args := []string{"run", "--rm", "--name", r.p.Name + "-release-" + r.sha[:7], "--network", "kamal", "--env-file", envFile}
	for _, v := range kamal.AppVolumes(r.p, r.generation) {
		args = append(args, "-v", v)
	}
	args = append(args, r.image, "sh", "-c", hook)
	code, err := r.d.Docker.Stream(r.ctx, r.dir, nil, r.report, args...)
	if err != nil || code != 0 {
		return fmt.Sprintf("release hook failed (exit %d%s); the old version keeps serving", code, errText(err))
	}
	return ""
}

// kamal runs Kamal in its container on the host network, with the generated
// files, the Docker socket, the houston user's SSH key, and the secrets in
// its environment (never its arguments).
// rebootChangedAccessories reboots each accessory whose running container
// carries a different config label than deploy.yml's: Kamal's boot skips
// an accessory whose container exists (spike S10). Volumes are kept.
func (r *run) rebootChangedAccessories() string {
	labels := kamal.AccessoryLabels(r.p, r.generation)
	names := make([]string, 0, len(labels))
	for name := range labels {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		out, err := r.d.Docker.Output("inspect", "-f", `{{index .Config.Labels "`+kamal.ConfigLabel+`"}}`, r.p.Name+"-"+name)
		if err == nil && strings.TrimSpace(string(out)) == labels[name] {
			continue
		}
		r.report.logf("%s's config changed; rebooting it (its volumes are kept).\n", name)
		if code, err := r.kamal("accessory", "reboot", name, "--version", r.sha); err != nil || code != 0 {
			return fmt.Sprintf("the %s accessory didn't reboot (exit %d%s)", name, code, errText(err))
		}
	}
	return ""
}

func (r *run) kamal(args ...string) (int, error) {
	return r.kamalWith(r.ctx, args...)
}

func (r *run) kamalWith(ctx context.Context, args ...string) (int, error) {
	return r.kamalTo(ctx, r.report, args...)
}

func (r *run) kamalTo(ctx context.Context, out io.Writer, args ...string) (int, error) {
	full := []string{"run", "--rm", "--name", "houston-kamal-" + r.p.Name, "--network", "host",
		"-v", r.kamalDir + ":/workdir", "-v", "/var/run/docker.sock:/var/run/docker.sock", "-v", r.o.SSHDir + ":/ssh:ro"}
	full = append(full, r.kamalArgs...)
	full = append(full, KamalImage)
	full = append(full, args...)
	return r.d.Docker.Stream(ctx, r.dir, r.kamalEnv, out, full...)
}

// kamalDeploy runs kamal deploy, and once more when it failed pulling the
// image. Kamal pulls first, before it takes its deploy lock or touches a
// container, so trying again repeats nothing it had changed. Docker's
// containerd store can fail to unpack a layer when several deploys pull the
// same layers at once ("failed to extract layer").
func (r *run) kamalDeploy() (int, error) {
	for try := 1; ; try++ {
		watch := &pullWatch{w: r.report}
		code, err := r.kamalTo(r.ctx, watch, "deploy", "--skip-push", "--version", r.sha)
		if (err == nil && code == 0) || try == 2 || !watch.pullFailed() || r.ctx.Err() != nil {
			return code, err
		}
		r.report.logf("The image pull failed, before Kamal changed anything; pulling once more.\n")
	}
}

// pullWatch passes kamal deploy's output on, following it (Kamal v2.12) to
// tell whether the command that failed was its pull of the app image: the
// last command it ran after "Pull app image..." was docker pull, and it
// never got to "Ensure kamal-proxy is running...".
type pullWatch struct {
	w       io.Writer
	line    []byte
	pulling bool   // past "Pull app image..."
	past    bool   // past the pull: Kamal has started changing things
	last    string // the last command Kamal ran in its pull step
}

var kamalRunning = regexp.MustCompile(`INFO \[[0-9a-f]+\] Running (.+) on \S+$`)

func (p *pullWatch) Write(b []byte) (int, error) {
	for _, c := range b {
		if c != '\n' {
			if len(p.line) < 4096 {
				p.line = append(p.line, c)
			}
			continue
		}
		p.see(string(p.line))
		p.line = p.line[:0]
	}
	return p.w.Write(b)
}

func (p *pullWatch) see(line string) {
	line = strings.TrimSpace(line)
	switch {
	case line == "Pull app image...":
		p.pulling = true
	case line == "Ensure kamal-proxy is running...":
		p.past = true
	case p.pulling:
		if m := kamalRunning.FindStringSubmatch(line); m != nil {
			p.last = m[1]
		}
	}
}

func (p *pullWatch) pullFailed() bool {
	return !p.past && strings.HasPrefix(p.last, "docker pull ")
}

func (r *run) docker(failure string, args ...string) string {
	code, err := r.d.Docker.Stream(r.ctx, r.dir, nil, r.report, args...)
	if err != nil || code != 0 {
		return fmt.Sprintf("%s (exit %d%s)", failure, code, errText(err))
	}
	return ""
}

func (r *run) fail(msg string) int {
	if r.ctx.Err() != nil {
		return r.stop() // the failure is the run being stopped
	}
	return r.noGo(msg)
}

// noGo finishes the run NO-GO with msg, whatever the context.
func (r *run) noGo(msg string) int {
	r.report.logf("NO-GO: %s\n", msg)
	r.report.finish("no_go", msg)
	fmt.Fprintf(r.o.Stderr, "houston deploy: %s\n", msg)
	return exitFailure
}

var (
	errTakenOver = errors.New("taken over")
	errLostTouch = errors.New("lost touch with Mission Control")
)

// stop ends a run whose context ended. Cancelling kills the docker CLI, not
// its container, so houston's own containers go first. A taken-over deploy
// isn't ours to report on or unlock; otherwise we held Kamal's lock, so we
// release it and report NO-GO.
func (r *run) stop() int {
	cause := context.Cause(r.ctx)
	r.d.Docker.Output("rm", "-f", "houston-kamal-"+r.p.Name, r.p.Name+"-release-"+r.sha[:7])
	if errors.Is(cause, errTakenOver) {
		fmt.Fprintf(r.o.Stderr, "houston deploy: deploy #%d was taken over by a newer deploy; stopped without touching it further\n", r.report.deploy.Number)
		return exitFailure
	}
	var msg string
	switch {
	case errors.Is(cause, errLostTouch):
		msg = fmt.Sprintf("lost touch with Mission Control for over %s; stopped so another deploy can safely take over", r.report.fenceAfter)
	case errors.Is(cause, context.DeadlineExceeded):
		msg = fmt.Sprintf("timed out after %s; stopped (Kamal only switches traffic to a healthy new version)", r.timeout)
	default:
		msg = fmt.Sprintf("stopped: %v", cause)
	}
	r.report.logf("NO-GO: %s\nReleasing Kamal's deploy lock.\n", msg)
	if code, err := r.kamalWith(context.Background(), "lock", "release", "--version", r.sha); err != nil || code != 0 {
		r.report.logf("kamal lock release: exit %d%s\n", code, errText(err))
	}
	r.report.finish("no_go", msg)
	fmt.Fprintf(r.o.Stderr, "houston deploy: %s\n", msg)
	return exitFailure
}

// afterSwitchNote is why the run ended after Kamal had already switched
// traffic: the deploy still finishes GO, and the note is kept on the row.
func (r *run) afterSwitchNote() string {
	cause := context.Cause(r.ctx)
	switch {
	case errors.Is(cause, errLostTouch):
		return fmt.Sprintf("lost touch with Mission Control for over %s after traffic had switched; the new version is serving", r.report.fenceAfter)
	case errors.Is(cause, context.DeadlineExceeded):
		return fmt.Sprintf("timed out after %s after traffic had switched; the new version is serving", r.timeout)
	default:
		return fmt.Sprintf("stopped after traffic had switched (%v); the new version is serving", cause)
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return ": " + err.Error()
}

// reporter tees step output to the terminal and the deploy's log in Mission
// Control, sent with each step, every heartbeat, and at the end. A 409 means
// the deploy was taken over, and a long stretch of failed reports means
// Mission Control is gone: either cancels the run.
type reporter struct {
	ctx        context.Context
	mission    Mission
	deploy     mission.Deploy
	out        io.Writer
	fenceAfter time.Duration
	staleAfter time.Duration // GO retry window after the switch, set at construction
	retryEvery time.Duration // between tries of a report that must get through
	cancel     context.CancelCauseFunc

	mu     sync.Mutex // buf, lastOK, closed, secrets
	buf    strings.Builder
	lastOK time.Time
	closed bool
	sendMu sync.Mutex // one report at a time, in order
	// secrets masks secret values in what's sent (hide); nil until they're known.
	secrets *strings.Replacer
}

// minHidden: shorter secret values aren't masked, since they'd hide ordinary
// text ("pw", "true").
const minHidden = 6

// hide masks each secret's value in the log sent to Mission Control from now
// on: "[secret NAME]". (A deploy refuses values with line breaks, so a value
// is one line.) The terminal, the runner's own output, still shows what ran.
func (r *reporter) hide(values map[string]string) {
	type secret struct{ value, name string }
	var found []secret
	for name, v := range values {
		if len(v) >= minHidden {
			found = append(found, secret{v, name})
		}
	}
	// Longest first: a value that contains another is masked whole.
	sort.Slice(found, func(i, j int) bool {
		if len(found[i].value) != len(found[j].value) {
			return len(found[i].value) > len(found[j].value)
		}
		return found[i].value < found[j].value
	})
	var pairs []string
	for _, s := range found {
		pairs = append(pairs, s.value, "[secret "+s.name+"]")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(pairs) > 0 {
		r.secrets = strings.NewReplacer(pairs...)
	}
}

// A log chunk may be at most 256 KiB (Deploy::CHUNK_CAP); stay well under.
const chunkSize = 200 << 10

func (r *reporter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.out.Write(p)
	r.buf.Write(p)
	return len(p), nil
}

func (r *reporter) logf(format string, args ...any) { fmt.Fprintf(r, format, args...) }

func (r *reporter) step(name string) { r.send(mission.Progress{Step: name}) }

func (r *reporter) finish(status, msg string) bool {
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	p := mission.Progress{Status: status, Error: msg}
	if status == "go" {
		return r.confirmedUntil(p, r.staleAfter)
	}
	ok := r.send(p)
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return ok
}

// heartbeat sends progress every interval (the log so far, or nothing), so
// Mission Control knows this deploy is alive. It returns a stop function.
func (r *reporter) heartbeat(every time.Duration) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				r.send(mission.Progress{})
			}
		}
	}()
	return func() { close(done) }
}

// send attaches the log written since the last report, in chunks. A chunk
// that doesn't get through goes back in the buffer for the next report.
// It says whether p got through.
func (r *reporter) send(p mission.Progress) bool {
	r.sendMu.Lock()
	defer r.sendMu.Unlock()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return false
	}
	log := r.buf.String()
	r.buf.Reset()
	if r.secrets != nil {
		// A secret may be split across writes: an unfinished last line
		// waits for the next report, unless this is the last one.
		if i := strings.LastIndexByte(log, '\n'); p.Status == "" && i+1 < len(log) && len(log)-(i+1) < chunkSize {
			r.buf.WriteString(log[i+1:])
			log = log[:i+1]
		}
		log = r.secrets.Replace(log)
	}
	r.mu.Unlock()

	for len(log) > chunkSize {
		if !r.post(mission.Progress{Log: log[:chunkSize]}) {
			r.requeue(log)
			return false
		}
		log = log[chunkSize:]
	}
	p.Log = log
	if !r.post(p) {
		r.requeue(log)
		return false
	}
	return true
}

func (r *reporter) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func (r *reporter) post(p mission.Progress) bool {
	start := time.Now()
	err := r.mission.Report(r.ctx, r.deploy, p)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case err == nil:
		// lastOK is the request start, which is never after the heartbeat_at
		// this report writes (Mission Control stamps it after reading the body).
		// Using the reply time would let the fence land after a takeover.
		r.lastOK = start
		return true
	case errors.Is(err, mission.ErrTakenOver):
		r.closed = true
		r.cancel(errTakenOver)
	case time.Since(r.lastOK) > r.fenceAfter:
		r.cancel(errLostTouch)
	}
	return false
}

func (r *reporter) requeue(log string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rest := r.buf.String()
	r.buf.Reset()
	r.buf.WriteString(log)
	r.buf.WriteString(rest)
}
