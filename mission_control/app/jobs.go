package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/jobs"

	"github.com/scttymn/houston/mission_control/app/api"
	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/backup"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/domains"
	"github.com/scttymn/houston/mission_control/app/services/gitremote"
	"github.com/scttymn/houston/mission_control/app/services/kamalproxy"
	"github.com/scttymn/houston/mission_control/app/services/removal"
)

func (a *App) DefineJobs() error {
	busy := jobs.Retry{Attempts: int((backup.Deadline+models.BackupStaleAfter)/backupWait) + 1, Wait: backupWait}
	gaveUp := func(ctx context.Context, args models.BackupArgs, err error) {
		models.New(a.DB.Write).GiveUpRun(ctx, models.GiveUpRunParams{Error: "waited 3 hours and 2 minutes for the project's running backup",
			Now: sql.NullTime{Time: time.Now(), Valid: true}, ID: args.RunID})
	}
	a.Backup = jobs.Define(a.Jobs, "backup", a.backup, jobs.Opts[models.BackupArgs]{Queue: "backups", Retry: busy, OnExhausted: gaveUp})
	a.Snapshot = jobs.Define(a.Jobs, "snapshot", a.backup, jobs.Opts[models.BackupArgs]{Queue: "snapshots", Retry: busy, OnExhausted: gaveUp})
	a.Check = jobs.Define(a.Jobs, "check_for_changes", a.checkForChanges, jobs.Opts[models.CheckArgs]{
		Limit: &jobs.Limit[models.CheckArgs]{To: 1, Key: func(c models.CheckArgs) string { return strconv.FormatInt(c.ProjectID, 10) }, Duration: 5 * time.Minute}})
	a.Poll = jobs.Define(a.Jobs, "poll_for_changes", a.pollForChanges, jobs.Opts[struct{}]{})
	a.Poll.Every(10*time.Minute, struct{}{})
	a.Schedule = jobs.Define(a.Jobs, "schedule_backups", a.scheduleBackups, jobs.Opts[struct{}]{})
	a.Schedule.Every(time.Minute, struct{}{})
	a.Prune = jobs.Define(a.Jobs, "prune_backups", a.prune, jobs.Opts[struct{}]{Queue: "backups"})
	if err := a.Prune.Cron("30 4 * * *", time.UTC, struct{}{}); err != nil {
		return err
	}
	a.Delete = jobs.Define(a.Jobs, "delete_project", a.deleteProject, jobs.Opts[models.DeletionArgs]{Queue: "deletions"})
	a.CleanRegistry = jobs.Define(a.Jobs, "clean_registry", a.cleanRegistry, jobs.Opts[models.DeletionArgs]{Queue: "deletions",
		Retry: jobs.Retry{Attempts: int(6 * time.Hour / registryWait), Wait: registryWait},
		OnExhausted: func(ctx context.Context, args models.DeletionArgs, err error) {
			a.noteDeletion(ctx, args.ID, "registry space wasn't freed: waited 6 hours ("+err.Error()+")")
		}})
	a.CopyCleanUp = jobs.Define(a.Jobs, "copy_cleanup", a.copyCleanUp, jobs.Opts[models.CopyArgs]{Queue: "deletions",
		Retry: jobs.Retry{Attempts: 60, Wait: copyWait},
		OnExhausted: func(ctx context.Context, args models.CopyArgs, err error) {
			q := models.New(a.DB.Write)
			if c, qerr := q.CopyByID(context.WithoutCancel(ctx), args.ID); qerr == nil {
				q.SettleCopy(context.WithoutCancel(ctx), models.SettleCopyParams{Status: c.Status, Log: c.Log, Now: time.Now(), ID: c.ID,
					Error: fmt.Sprintf("%s; %s wasn't removed (%v): delete it by hand", c.Error, c.ToName, err)})
			}
		}})
	a.ServerUpdate = jobs.Define(a.Jobs, "server_update", a.settleUpdate, jobs.Opts[models.UpdateArgs]{})
	a.ServerUpdate.Every(time.Minute, models.UpdateArgs{})
	a.LatestRelease = jobs.Define(a.Jobs, "check_latest_release", a.checkLatestRelease, jobs.Opts[struct{}]{})
	a.LatestRelease.Every(6*time.Hour, struct{}{})
	a.InitDNS = jobs.Define(a.Jobs, "init_project_dns", a.initProjectDNS, jobs.Opts[models.InitDNSArgs]{
		Retry: jobs.Retry{Attempts: 10, Wait: 30 * time.Second},
	})
	a.SweepDNS = jobs.Define(a.Jobs, "sweep_uninitialized_dns", a.sweepUninitializedDNS, jobs.Opts[struct{}]{})
	a.SweepDNS.Every(time.Minute, struct{}{})
	return nil
}

func (a *App) domainsManager() domains.Manager {
	return domains.Manager{DB: a.DB, Docker: a.DockerCLI, Cloudflare: a.Cloudflare, Services: a.Services, Live: a.Live, Board: api.FlightBoard, Log: a.Log}
}

func (a *App) initProjectDNS(ctx context.Context, args models.InitDNSArgs) error {
	q := models.New(a.DB.Read)
	inst, err := q.CurrentInstallation(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := q.ProjectByID(ctx, args.ProjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !p.DnsInitialized {
		return a.domainsManager().PointFirstServe(ctx, inst, p)
	}
	if p.HasNotLiveDefault(inst.BaseDomain) {
		return a.domainsManager().ActivateNotLiveDefault(ctx, inst, p)
	}
	return nil
}

func (a *App) sweepUninitializedDNS(ctx context.Context, _ struct{}) error {
	q := models.New(a.DB.Read)
	inst, err := q.CurrentInstallation(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	mgr := a.domainsManager()
	if (dns.DNS{Installation: inst, API: a.Cloudflare}).Configured() {
		projects, err := q.ProjectsNeedingDNSInit(ctx)
		if err != nil {
			return err
		}
		for _, p := range projects {
			if err := mgr.PointFirstServe(ctx, inst, p); err != nil {
				a.Log.Warn("deferred initial DNS setup didn't finish", "project", p.Name, "err", err)
			}
		}
	}
	return a.sweepStaleNotLiveDefaults(ctx, q, inst, mgr)
}

func (a *App) sweepStaleNotLiveDefaults(ctx context.Context, q *models.Queries, inst models.Installation, mgr domains.Manager) error {
	if inst.BaseDomain == "" || a.DockerCLI == nil {
		return nil
	}
	all, err := q.Projects(ctx)
	if err != nil {
		return err
	}
	var candidates []models.Project
	for _, p := range all {
		if p.DnsInitialized && p.HasNotLiveDefault(inst.BaseDomain) {
			candidates = append(candidates, p)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	services, err := (kamalproxy.Proxy{Docker: a.DockerCLI}).ReadState(ctx)
	if err != nil {
		a.Log.Warn("couldn't read kamal-proxy state to sweep NOT LIVE defaults", "err", err)
		return nil
	}
	for _, p := range candidates {
		if _, err := q.BusyDeploy(ctx, p.ID); err == nil {
			continue
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		svc, ok := services[p.Name+"-web"]
		if !ok || !slices.Contains(svc.Hosts, p.Host(inst.BaseDomain)) {
			continue
		}
		if err := mgr.ActivateNotLiveDefault(ctx, inst, p); err != nil {
			a.Log.Warn("deferred activation of NOT LIVE default subdomain didn't finish", "project", p.Name, "err", err)
		}
	}
	return nil
}

func (a *App) scheduleBackups(ctx context.Context, _ struct{}) error {
	q := models.New(a.DB.Read)
	inst, err := q.CurrentInstallation(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	projects, err := q.Projects(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, p := range projects {
		if len(p.Volumes.V) == 0 && len(p.Databases.V) == 0 {
			continue
		}
		served, err := q.ProjectHasServed(ctx, p.ID)
		if err != nil || !served {
			continue
		}
		if deleting, err := models.Deleting(ctx, q, p.ID); err != nil || deleting {
			continue
		}
		location, err := q.BackupLocationFor(ctx, p.BackupLocationID.Int64)
		if err != nil {
			continue
		}
		schedule, err := models.ParseSchedule(p.BackupSchedule, inst.Zone())
		if err != nil {
			continue
		}
		if due, err := schedule.Due(ctx, q, p.ID, now); err != nil || !due {
			continue
		}
		err = a.DB.Tx(ctx, func(tx *db.Tx) error {
			_, err := models.RequestScheduledBackup(ctx, tx, a.Backup, p, location, schedule.Today(now), now)
			return err
		})
		if err != nil && !db.IsUnique(err) {
			return err
		}
	}
	return nil
}

const pruneTimeout = 3 * time.Hour

func (a *App) prune(ctx context.Context, _ struct{}) error {
	locations, err := models.New(a.DB.Read).PrunedLocations(ctx)
	if err != nil {
		return err
	}
	for _, l := range locations {
		env := backup.ResticEnv(l)
		ran := a.DockerCLI.Run(ctx, backup.ResticArgs(l, env, []string{"prune", "--retry-lock", "30m"}, "", nil), dockercmd.Opts{Env: env, Timeout: pruneTimeout})
		now := time.Now()
		q := models.New(a.DB.Write)
		if ran.OK {
			err = q.SetPruned(ctx, models.SetPrunedParams{PrunedAt: sql.NullTime{Time: now, Valid: true}, UpdatedAt: now, ID: l.ID})
		} else {
			problem := lastLines(ran.Output, 5)
			if len(problem) > 2000 {
				problem = problem[:1997] + "..."
			}
			a.Log.Error("prune failed", "location", l.Name, "err", problem)
			err = q.SetPruneError(ctx, models.SetPruneErrorParams{PruneError: problem, UpdatedAt: now, ID: l.ID})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(strings.Join(lines[max(0, len(lines)-n):], "\n"))
}

func (a *App) deleteProject(ctx context.Context, args models.DeletionArgs) error {
	r := removal.Removal{DB: a.DB, Docker: a.DockerCLI, Registry: a.Registry, Cloudflare: a.Cloudflare, Services: a.Services,
		Backups:   backup.Runner{DB: a.DB, Docker: a.DockerCLI, Tools: a.Tools, ToolsBin: a.ToolsBin, Log: a.Log, Snapshots: a.Snapshots},
		Snapshots: a.Snapshots, Tools: a.Tools, KamalHome: a.KamalHome, Log: a.Log, Refresh: func() { a.Live.Refresh(api.FlightBoard, "") }}
	err := r.Do(ctx, args.ID, func(ctx context.Context, id int64) error {
		_, err := a.CleanRegistry.Enqueue(ctx, models.DeletionArgs{ID: id})
		return err
	})
	if err != nil {
		return jobs.Discard(err)
	}
	return nil
}

func (a *App) settleUpdate(ctx context.Context, args models.UpdateArgs) error {
	changed, err := a.Updater.Settle(ctx, time.Now())
	if err != nil {
		return err
	}
	if changed {
		a.Live.Refresh(api.FlightBoard, "")
	}
	if args.Follow {
		if running, err := models.New(a.DB.Read).UpdateRunning(ctx); err != nil || !running {
			return err
		}
		_, err = a.ServerUpdate.EnqueueIn(ctx, args, api.FollowEvery)
	}
	return err
}

const copyWait = 30 * time.Second

func (a *App) copyCleanUp(ctx context.Context, args models.CopyArgs) error {
	q := models.New(a.DB.Read)
	c, err := q.CopyByID(ctx, args.ID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!c.ProjectID.Valid || c.HandedOverAt.Valid) {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := q.ProjectByID(ctx, c.ProjectID.Int64)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if deleting, err := models.Deleting(ctx, q, p.ID); err != nil || deleting {
		return err
	}
	why := "failed"
	if strings.HasPrefix(c.Error, "cancelled") {
		why = "was cancelled"
	}
	var deletion models.ProjectDeletion
	err = a.DB.Tx(ctx, func(tx *db.Tx) (err error) {
		deletion, err = models.RequestDeletion(ctx, tx, p, p.Name, true, "Houston (the copy of "+c.FromName+" "+why+")", time.Now())
		return err
	})
	var refused models.Refused
	if errors.As(err, &refused) {
		return errors.New(refused.Msg)
	}
	if err != nil {
		return err
	}
	_, err = a.Delete.Enqueue(ctx, models.DeletionArgs{ID: deletion.ID})
	return err
}

const registryWait = 30 * time.Second

func (a *App) cleanRegistry(ctx context.Context, args models.DeletionArgs) error {
	now := time.Now()
	var busy error
	err := a.DB.Tx(ctx, func(tx *db.Tx) error {
		q := models.New(tx)
		d, err := q.LiveDeployInFlight(ctx, now.Add(-models.StaleAfter))
		if err == nil {
			what := "deploy"
			if d.Kind == "restore" {
				what = "restore"
			}
			busy = fmt.Errorf("%s #%d of %s is in flight", what, d.Number, d.Project)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		taken, err := q.TakeRegistryLock(ctx, models.TakeRegistryLockParams{Now: sql.NullTime{Time: now, Valid: true},
			Stale: sql.NullTime{Time: now.Add(-models.RegistryCleanupStale), Valid: true}})
		if err == nil && taken == 0 {
			busy = errors.New("the registry is already being cleaned")
		}
		return err
	})
	if err != nil {
		return err
	}
	if busy != nil {
		return busy
	}
	freed, err := a.Registry.Collect(ctx)
	models.New(a.DB.Write).ReleaseRegistryLock(context.Background())
	if err != nil {
		a.noteDeletion(ctx, args.ID, "registry space wasn't freed: "+err.Error())
		return nil
	}
	line := "ok  registry space freed"
	if freed != "" {
		line += " (" + freed + ")"
	}
	a.noteDeletion(ctx, args.ID, line)
	return nil
}

func (a *App) noteDeletion(ctx context.Context, id int64, line string) {
	models.New(a.DB.Write).NoteDeletion(context.WithoutCancel(ctx), models.NoteDeletionParams{Line: line + "\n", Now: time.Now(), ID: id})
}

func (a *App) checkLatestRelease(ctx context.Context, _ struct{}) error {
	_, changed, err := a.Release.Check(ctx, a.DB, time.Now())
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		a.Log.Warn("couldn't check the latest release", "err", err)
		return nil
	}
	if changed {
		a.Live.Refresh(api.FlightBoard, "")
	}
	return nil
}

func (a *App) Refs(ctx context.Context, p models.Project) (map[string]string, string) {
	return a.Git.Refs(ctx, gitremote.Link{RepoURL: p.RepoUrl, DeployKey: p.DeployKeyPrivate.Reveal()})
}

func (a *App) checkForChanges(ctx context.Context, args models.CheckArgs) error {
	p, err := models.New(a.DB.Read).ProjectByID(ctx, args.ProjectID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && p.RepoUrl == "" {
		return nil
	}
	if err != nil {
		return err
	}
	queued, err := models.CheckForChanges(ctx, a.DB, a.Refs, p, time.Now())
	if len(queued) > 0 {
		a.Live.Refresh(api.FlightBoard, "")
	}
	return err
}

func (a *App) pollForChanges(ctx context.Context, _ struct{}) error {
	ids, err := models.New(a.DB.Read).PolledProjects(ctx)
	for _, id := range ids {
		if _, err := a.Check.Enqueue(ctx, models.CheckArgs{ProjectID: id}); err != nil {
			return err
		}
	}
	return err
}

const backupWait = 30 * time.Second

var Queues = map[string]int{"default": 3, "backups": 1, "snapshots": 2, "deletions": 1}

func (a *App) backup(ctx context.Context, args models.BackupArgs) error {
	err := backup.Runner{DB: a.DB, Docker: a.DockerCLI, Tools: a.Tools, ToolsBin: a.ToolsBin, Log: a.Log, Snapshots: a.Snapshots,
		Refresh: func() { a.Live.Refresh(api.FlightBoard, "") }}.Do(ctx, args.RunID)
	if err == nil || errors.Is(err, models.ErrBusy) {
		return err
	}
	return jobs.Discard(err)
}
