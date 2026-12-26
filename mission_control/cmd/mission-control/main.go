package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/scttymn/gantry/crypt"
	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/images"
	"github.com/scttymn/gantry/jobs"
	"github.com/scttymn/gantry/live"
	"github.com/scttymn/gantry/sign"

	"github.com/scttymn/houston/mission_control/app"
	"github.com/scttymn/houston/mission_control/app/projects"
	"github.com/scttymn/houston/mission_control/app/services/appstats"
	"github.com/scttymn/houston/mission_control/app/services/backup"
	"github.com/scttymn/houston/mission_control/app/services/cfsettings"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/gitremote"
	"github.com/scttymn/houston/mission_control/app/services/owncontainer"
	"github.com/scttymn/houston/mission_control/app/services/port"
	"github.com/scttymn/houston/mission_control/app/services/registry"
	"github.com/scttymn/houston/mission_control/app/services/release"
	"github.com/scttymn/houston/mission_control/app/services/serverupdate"
	"github.com/scttymn/houston/mission_control/app/services/systemstatus"
	"github.com/scttymn/houston/mission_control/assets"
	"github.com/scttymn/houston/mission_control/config"
	"github.com/scttymn/houston/mission_control/db/migrations"
	"github.com/scttymn/houston/mission_control/db/seeds"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	os.Exit(command(ctx, config.FromEnv(), logger, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

const usage = `usage:
  mission-control                        serve (the default), and run the jobs unless JOBS_IN_SERVER=false
  mission-control jobs                   run the background jobs alone
  mission-control assets [DIR]           the assets precompiled, into DIR (assets/built; the build runs it)
  mission-control db migrate|rollback [N]|status|seed|reset|console
  mission-control backup-sqlite DATA OUT a backup's SQLite copies (its helper container runs it)
  mission-control tasks                  the app's own tasks (app/tasks.go)
  mission-control task NAME [ARGS...]    run one
`

func command(ctx context.Context, cfg config.Config, logger *slog.Logger, args []string, in io.Reader, out, errOut io.Writer) int {
	name := "serve"
	if len(args) > 0 {
		name, args = args[0], args[1:]
	}
	var err error
	switch name {
	case "serve":
		err = serve(ctx, cfg, logger, nil)
	case "jobs":
		err = runJobs(ctx, cfg, logger)
	case "assets":
		dir := filepath.Join("assets", "built")
		if len(args) > 0 {
			dir = args[0]
		}
		if why := images.AVIFSlow(); why != "" {
			fmt.Fprintf(errOut, "assets: no AVIF copies, as %s: the encoder would take minutes a copy here; the pictures are WebP alone\n", why)
		}
		var made int
		made, err = assets.All.Precompile(ctx, dir)
		if err == nil {
			fmt.Fprintf(out, "assets: precompiled into %s (%d picture copies made)\n", dir, made)
		}
	case "db":
		return dbCommand(ctx, cfg, args, in, out, errOut)
	case "backup-sqlite":
		if len(args) != 2 {
			fmt.Fprint(errOut, usage)
			return 2
		}
		report := backup.CopySQLite(args[0], args[1])
		json.NewEncoder(out).Encode(report)
		if len(report.Errors) > 0 {
			return 1
		}
		return 0
	case "tasks":
		for _, t := range app.Tasks {
			fmt.Fprintf(out, "%-20s %s\n", t.Name, t.Help)
		}
		return 0
	case "task":
		err = task(ctx, cfg, logger, args, out)
	default:
		fmt.Fprint(errOut, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(errOut, "mission-control:", err)
		return 1
	}
	return 0
}

func build(ctx context.Context, cfg config.Config, logger *slog.Logger) (a *app.App, close func(), err error) {
	if err := useKeys(cfg); err != nil {
		return nil, nil, err
	}
	database, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			database.Close()
		}
	}()
	if err := migrations.Up(ctx, database); err != nil {
		return nil, nil, err
	}
	if err := seeds.Run(ctx, database); err != nil {
		return nil, nil, err
	}
	key, err := sign.Key(ctx, database, cfg.SecretKey)
	if err != nil {
		return nil, nil, err
	}
	queue, err := jobs.New(ctx, database, jobs.Options{Log: logger, Queues: app.Queues})
	if err != nil {
		return nil, nil, err
	}
	signer := sign.Signer{Key: key}
	identity := cfg.SecretKeyBase
	if identity == "" {
		identity = string(key)
	}
	version := app.HoustonVersion(os.Getenv("HOUSTON_VERSION"), os.Getenv("HOUSTON_SOURCE_SHA"))
	hostname, _ := os.Hostname()
	runners, _ := strconv.Atoi(cfg.Runners)
	own := owncontainer.Own{Docker: dockercmd.Docker, Hostname: hostname}
	stats := &appstats.Stats{Docker: dockercmd.Docker, Log: logger}
	resources := projects.NewResourceStream(database, stats, logger)
	defer func() {
		if err != nil {
			resources.Close()
		}
	}()
	a = &app.App{DB: database, Log: logger, Signer: signer, Jobs: queue, Live: live.New(signer, live.Options{Log: logger}),
		Identity: app.Identity(identity), RunnerToken: cfg.RunnerToken, TunnelHost: cfg.TunnelHost, TunnelTokenPath: cfg.TunnelTokenPath,
		Services: dns.Services{MissionControl: cfg.MissionControlURL, Apps: cfg.AppsURL}, DockerCLI: dockercmd.Docker, Snapshots: &backup.Snapshots{Docker: dockercmd.Docker}, Tools: cfg.ToolsImage, ToolsBin: "/app", KnownHosts: cfg.KnownHosts, Git: gitremote.Git{Run: gitremote.Exec, KnownHosts: cfg.KnownHosts},
		Version: version, Release: release.Checker{API: "https://api.github.com", Repo: cfg.Repo, Version: version},
		KamalHome: cfg.KamalHome, Registry: registry.Registry{URL: cfg.RegistryURL, ComposeProject: cfg.ComposeProject, Docker: dockercmd.Docker},
		Updater: serverupdate.Updater{DB: database, Docker: dockercmd.Docker, Own: own, Version: version, Repo: cfg.Repo, RunnerImage: cfg.RunnerImage,
			Runners: cfg.Runners, Log: logger},
		Port: &port.Port{DB: database, Own: own, RunnerImage: cfg.RunnerImage}, Stats: stats, Resources: resources,
		SystemStatus: &systemstatus.Status{Registry: cfg.RegistryURL, Identity: app.Identity(identity)}, Runners: runners,
		CloudflareSettings: &cfsettings.Settings{DB: database, Services: dns.Services{MissionControl: cfg.MissionControlURL, Apps: cfg.AppsURL}}}
	if err := a.DefineJobs(); err != nil {
		return nil, nil, err
	}
	return a, func() {
		a.Resources.Close()
		database.Close()
	}, nil
}

func serve(ctx context.Context, cfg config.Config, logger *slog.Logger, listening chan<- string) error {
	a, closeDB, err := build(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeDB()
	server := &http.Server{Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	server.RegisterOnShutdown(a.Live.Close)
	server.RegisterOnShutdown(a.Resources.Close)

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	logger.Info("listening", "addr", ln.Addr().String(), "env", cfg.Env)
	if listening != nil {
		listening <- ln.Addr().String()
	}
	jobsCtx, stopJobs := context.WithCancel(ctx)
	jobsDone := make(chan error, 1)
	if cfg.JobsInServer {
		go func() { jobsDone <- a.Jobs.Run(jobsCtx) }()
	} else {
		jobsDone <- nil
	}
	defer func() { stopJobs(); <-jobsDone }()
	resCtx, stopResources := context.WithCancel(ctx)
	resDone := make(chan struct{})
	go func() {
		defer close(resDone)
		a.Resources.Run(resCtx)
	}()
	defer func() { stopResources(); <-resDone }()
	errs := make(chan error, 1)
	go func() { errs <- server.Serve(ln) }()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func runJobs(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	a, closeDB, err := build(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeDB()
	logger.Info("running jobs", "env", cfg.Env)
	return a.Jobs.Run(ctx)
}

func task(ctx context.Context, cfg config.Config, logger *slog.Logger, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("which task? `mission-control tasks` lists them")
	}
	for _, t := range app.Tasks {
		if t.Name != args[0] {
			continue
		}
		if err := useKeys(cfg); err != nil {
			return err
		}
		database, err := db.Open(ctx, cfg.DatabaseURL)
		if err != nil {
			return err
		}
		defer database.Close()
		if err := migrations.Up(ctx, database); err != nil {
			return err
		}
		return t.Run(ctx, app.TaskEnv{DB: database, Log: logger, Out: out}, args[1:])
	}
	return fmt.Errorf("no task %q: `mission-control tasks` lists them", args[0])
}

func useKeys(cfg config.Config) error {
	keys, err := crypt.ParseKeys(cfg.EncryptionKeys)
	if err == nil && len(keys) == 0 {
		err = errors.New("ENCRYPTION_KEYS is missing: 32 random bytes in base64 (openssl rand -base64 32)")
	}
	if err != nil {
		return err
	}
	return crypt.Use(keys...)
}
