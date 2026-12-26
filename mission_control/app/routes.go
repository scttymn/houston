package app

import (
	"log/slog"
	"net/http"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/jobs"
	"github.com/scttymn/gantry/live"
	"github.com/scttymn/gantry/sign"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/api"
	"github.com/scttymn/houston/mission_control/app/deploys"
	"github.com/scttymn/houston/mission_control/app/links"
	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/projects"
	"github.com/scttymn/houston/mission_control/app/services/appstats"
	"github.com/scttymn/houston/mission_control/app/services/backup"
	"github.com/scttymn/houston/mission_control/app/services/cfsettings"
	"github.com/scttymn/houston/mission_control/app/services/cfsetup"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/gitremote"
	"github.com/scttymn/houston/mission_control/app/services/maintenance"
	"github.com/scttymn/houston/mission_control/app/services/port"
	"github.com/scttymn/houston/mission_control/app/services/registry"
	"github.com/scttymn/houston/mission_control/app/services/release"
	"github.com/scttymn/houston/mission_control/app/services/serverupdate"
	"github.com/scttymn/houston/mission_control/app/services/systemstatus"
	"github.com/scttymn/houston/mission_control/app/settings"
	"github.com/scttymn/houston/mission_control/app/setup"
	"github.com/scttymn/houston/mission_control/assets"
)

type App struct {
	DB                             *db.DB
	Log                            *slog.Logger
	Signer                         sign.Signer
	Jobs                           *jobs.Queue
	Live                           *live.Hub
	Identity                       string
	RunnerToken                    string
	Version                        string
	Cloudflare                     string
	Services                       dns.Services
	DockerCLI                      dockercmd.Downloader
	Snapshots                      *backup.Snapshots
	Tools                          string
	ToolsBin                       string
	KnownHosts                     string
	Backup                         *jobs.Job[models.BackupArgs]
	Snapshot                       *jobs.Job[models.BackupArgs]
	Check                          *jobs.Job[models.CheckArgs]
	Poll                           *jobs.Job[struct{}]
	Schedule, Prune, LatestRelease *jobs.Job[struct{}]
	Release                        release.Checker
	Delete, CleanRegistry          *jobs.Job[models.DeletionArgs]
	CopyCleanUp                    *jobs.Job[models.CopyArgs]
	InitDNS                        *jobs.Job[models.InitDNSArgs]
	SweepDNS                       *jobs.Job[struct{}]
	Updater                        serverupdate.Updater
	ServerUpdate                   *jobs.Job[models.UpdateArgs]
	Port                           *port.Port
	Stats                          *appstats.Stats
	Resources                      *projects.ResourceStream
	CloudflareSettings             *cfsettings.Settings
	SystemStatus                   *systemstatus.Status
	Runners                        int
	Registry                       registry.Registry
	KamalHome                      string
	Git                            gitremote.Git
	Limits                         web.Limits
	TunnelHost, TunnelTokenPath    string
}

func (a *App) Handler() http.Handler {
	return a.Router().Handler()
}

func (a *App) Router() *web.Router {
	rt := web.NewRouter(a.Log, nil)
	rt.Proxies = a.proxies()
	rt.Public = assets.All

	runner := api.Controller{DB: a.DB, Log: a.Log, Cloudflare: a.Cloudflare, Services: a.Services, Tools: a.Tools, Live: a.Live, KnownHosts: a.KnownHosts, Backup: a.Backup,
		Snapshot: a.Snapshot, Check: a.Check, Limits: &a.Limits, DockerCLI: a.DockerCLI, SnapshotList: a.Snapshots, Refs: a.Refs, Git: a.Git,
		Delete: a.Delete, CopyCleanUp: a.CopyCleanUp, InitDNS: a.InitDNS, Updater: a.Updater, FollowUpdate: a.ServerUpdate, Port: a.Port, Release: a.Release, Stats: a.Stats,
		CloudflareSettings: a.CloudflareSettings, SystemStatus: a.SystemStatus}

	maintenancePages := projects.Controller{DB: a.DB}
	rt.Constraint(a.appHost, func(s *web.Scope) {
		s.Handle("/", maintenancePages.ShowMaintenance)
	})

	rt.Constraint(a.hooksHost, func(s *web.Scope) {
		s.Handle("GET /ping", a.ping)
		s.Handle("POST /{name}", runner.Webhook)
		s.Handle("/", notFound)
	})

	rt.Handle("GET /ping", a.ping)

	rt.Scope("/api", api.Door{DB: a.DB, RunnerToken: a.RunnerToken}.Pipeline(), func(s *web.Scope) {
		s.Handle("POST /projects/sync", runner.Sync)
		s.Handle("GET /projects/{name}/secrets/{key}", runner.Secret)
		s.Handle("POST /projects/{name}/deploys", runner.StartDeploy)
		s.Handle("PATCH /deploys/{id}", runner.Report)
		s.Handle("POST /runner/jobs/claim", runner.Claim)
		s.Handle("POST /deploys/{id}/snapshot", runner.RequestSnapshot)
		s.Handle("GET /deploys/{id}/snapshot", runner.ShowSnapshot)
		s.Handle("POST /deploys/{id}/restore_data", runner.RequestRestoreData)
		s.Handle("GET /deploys/{id}/restore_data", runner.ShowRestoreData)
		s.Handle("POST /deploys/{id}/copy_data", runner.CreateCopyData)
		s.Handle("GET /deploys/{id}/copy_data", runner.ShowCopyData)
		s.Handle("POST /deploys/{id}/handover", runner.Handover)
		s.Handle("GET /deploys/{id}/handover", runner.ShowHandover)
	})

	remote := api.V1{Controller: runner, Version: a.Version}
	rt.Scope("/api/v1", api.V1Door{DB: a.DB}.Pipeline(), func(s *web.Scope) {
		s.Handle("GET /me", remote.Me)
		s.Handle("GET /settings", remote.Settings)
		s.Handle("GET /update", remote.Update)
		s.Handle("POST /update", remote.StartUpdate)
		s.Handle("POST /update/check", remote.CheckRelease)
		s.Handle("GET /port", remote.ShowPort)
		s.Handle("GET /cloudflare", remote.CloudflareView)
		s.Handle("PUT /cloudflare/token", remote.CloudflareToken)
		s.Handle("POST /cloudflare/repair", remote.RepairCloudflare)
		s.Handle("GET /storage", remote.Storage)
		s.Handle("GET /projects", remote.Projects)
		s.Handle("GET /projects/{name}", remote.Project)
		s.Handle("DELETE /projects/{name}", remote.DeleteProject)
		s.Handle("GET /deletions/{id}", remote.Deletion)
		s.Handle("GET /projects/{name}/deploys", remote.Deploys)
		s.Handle("POST /projects/{name}/deploys", remote.DeployNow)
		s.Handle("POST /projects/{name}/restores", remote.RequestRestore)
		s.Handle("POST /links", remote.StartLink)
		s.Handle("POST /links/{id}/access", remote.LinkAccess)
		s.Handle("POST /links/{id}/read", remote.ReadLink)
		s.Handle("POST /links/{id}/save", remote.SaveLink)
		s.Handle("GET /projects/{name}/deploys/{number}", remote.Deploy)
		s.Handle("GET /projects/{name}/backups/{id}", remote.ShowBackup)
		s.Handle("GET /projects/{name}/volumes", remote.Volumes)
		s.Handle("GET /projects/{name}/webhook", remote.Webhook)
		s.Handle("GET /projects/{name}/secrets", remote.Secrets)
		s.Handle("GET /projects/{name}/domains", remote.Domains)
		s.Handle("POST /projects/{name}/domains", remote.AddDomain)
		s.Handle("DELETE /projects/{name}/domains/{domain}", remote.RemoveDomain)
		for _, method := range []string{"PATCH", "PUT"} {
			s.Handle(method+" /settings", remote.UpdateSettings)
			s.Handle(method+" /port", remote.SetPort)
			s.Handle(method+" /storage/{location}", remote.DefaultStorage)
			s.Handle(method+" /projects/{name}/secrets/{key}", remote.SetSecret)
			s.Handle(method+" /projects/{name}/maintenance", remote.Maintenance)
			s.Handle(method+" /projects/{name}/volumes/{volume}", remote.ChooseVolume)
			s.Handle(method+" /projects/{name}/backup_target", remote.BackupTarget)
			s.Handle(method+" /projects/{name}/repo", remote.MoveRepo)
			s.Handle(method+" /projects/{name}/domains", remote.UpdateDomains)
		}
		s.Handle("POST /projects/{name}/secrets/{key}/generate", remote.GenerateSecret)
		s.Handle("DELETE /projects/{name}/secrets/{key}", remote.RemoveSecret)
		s.Handle("POST /projects/{name}/webhook/rotate", remote.RotateWebhook)
		s.Handle("POST /projects/{name}/backups", remote.BackupNow)
		s.Handle("POST /projects/{name}/copy", remote.RequestCopy)
		s.Handle("POST /projects/{name}/copy/cancel", remote.CancelCopy)
		s.Handle("POST /projects/{name}/copy/undo", remote.UndoCopy)
		s.Handle("GET /projects/{name}/logs", remote.Logs)
		s.Handle("POST /projects/{name}/exec", remote.Exec)
		s.Handle("GET /projects/{name}/snapshots", remote.Snapshots)
		s.Handle("GET /projects/{name}/snapshots/{id}/download", remote.DownloadSnapshot)
	})

	signIn := a.signIn()
	rt.Scope("", web.Pipeline{a.firstRun}, func(s *web.Scope) { signIn.Routes(s) })
	firstRun := setup.Controller{DB: a.DB, SignIn: signIn, Limits: &a.Limits,
		Cloudflare: cfsetup.Setup{DB: a.DB, API: a.Cloudflare, Services: a.Services, TokenPath: a.TunnelTokenPath}, Docker: a.DockerCLI}
	rt.Handle("GET /setup", firstRun.Show)
	rt.Handle("POST /setup", firstRun.Create)
	rt.Scope("/setup", web.Pipeline{signIn.Required}, func(s *web.Scope) {
		s.Handle("GET /cloudflare", firstRun.ShowCloudflare)
		s.Handle("POST /cloudflare", firstRun.ConnectCloudflare)
		s.Scope("", web.Pipeline{firstRun.StorageStep}, func(s *web.Scope) {
			s.Handle("GET /storage", firstRun.ShowStorage)
			s.Handle("POST /storage", firstRun.CreateStorage)
			s.Handle("POST /storage/finish", firstRun.FinishStorage)
			s.Handle("GET /storage/password.txt", firstRun.StoragePassword)
		})
	})
	rt.Handle("GET /session/new", func(w http.ResponseWriter, r *http.Request) error {
		http.Redirect(w, r, "/sign-in", http.StatusMovedPermanently)
		return nil
	})
	pages := projects.Controller{DB: a.DB, Live: a.Live, Signer: a.Signer, Stats: a.Stats, Status: a.SystemStatus, Version: a.Version,
		Refs: a.Refs, Git: a.Git, Backup: a.Backup,
		Maintenance: maintenance.Switch{DB: a.DB, Services: a.Services, Cloudflare: a.Cloudflare},
		Snapshots:   a.Snapshots, Docker: a.DockerCLI, Cloudflare: a.Cloudflare, Services: a.Services, Delete: a.Delete, CopyCleanUp: a.CopyCleanUp, Log: a.Log}
	settingsPages := settings.Controller{DB: a.DB, Signer: a.Signer, Live: a.Live, Board: projects.FlightBoard, Version: a.Version, Docker: a.DockerCLI,
		Status: a.SystemStatus, Cloudflare: a.CloudflareSettings, Port: a.Port, Release: a.Release, Updater: a.Updater, Follow: a.ServerUpdate,
		MissionControl: a.Services.MissionControl}
	addProject := links.Controller{DB: a.DB, Signer: a.Signer, Git: a.Git, Live: a.Live, Refs: a.Refs, Board: projects.FlightBoard}
	deployPages := deploys.Controller{DB: a.DB, Live: a.Live, Signer: a.Signer}
	rt.Scope("", web.Pipeline{a.firstRun, signIn.Required, a.nextStep, a.page}, func(s *web.Scope) {
		s.Handle("GET /{$}", pages.Index)
		s.Handle("GET /projects/{name}", pages.ShowProject)
		s.Handle("GET /projects/{name}/deploys/{number}", deployPages.Show)
		s.Handle("POST /projects/{name}/check", pages.Check)
		s.Handle("POST /projects/{name}/rotate_webhook", pages.RotateWebhook)
		s.Handle("POST /projects/{name}/deploys", pages.Deploy)
		s.Handle("POST /projects/{name}/backups", pages.BackUp)
		s.Handle("PATCH /projects/{name}/volumes/{volume}", pages.ChooseVolume)
		s.Handle("PATCH /projects/{name}/backup_target", pages.BackupTarget)
		s.Handle("PATCH /projects/{name}/repo", pages.MoveRepo)
		s.Handle("POST /projects/{name}/domains", pages.AddDomain)
		s.Handle("DELETE /projects/{name}/domains/{domain}", pages.RemoveDomain)
		s.Handle("PATCH /projects/{name}/domains/default_subdomain", pages.SetDefaultSubdomain)
		s.Handle("PATCH /projects/{name}/domains/cloudflare", pages.SetCloudflareAutoConfig)
		s.Handle("PATCH /projects/{name}/maintenance", pages.ToggleMaintenance)
		s.Handle("GET /projects/{name}/maintenance/preview", pages.PreviewMaintenance)
		s.Handle("PUT /projects/{name}/secrets/{key}", pages.SetSecret)
		s.Handle("PATCH /projects/{name}/secrets/{key}", pages.SetSecret)
		s.Handle("DELETE /projects/{name}/secrets/{key}", pages.RemoveSecret)
		s.Handle("POST /projects/{name}/secrets/{key}/generate", pages.GenerateSecret)
		s.Handle("GET /projects/{name}/snapshots", pages.ShowSnapshots)
		s.Handle("GET /projects/{name}/snapshots/{id}/download", pages.DownloadSnapshot)
		s.Handle("GET /projects/{name}/restores/new", pages.NewRestore)
		s.Handle("POST /projects/{name}/restores", pages.CreateRestore)
		s.Handle("GET /projects/{name}/copy/new", pages.NewCopy)
		s.Handle("POST /projects/{name}/copy", pages.CreateCopy)
		s.Handle("POST /projects/{name}/copy/cancel", pages.CancelCopy)
		s.Handle("POST /projects/{name}/copy/undo", pages.UndoCopy)
		s.Handle("GET /projects/{name}/deletion/new", pages.NewDeletion)
		s.Handle("POST /projects/{name}/deletion", pages.CreateDeletion)
		s.Handle("GET /deletions/{id}", pages.ShowDeletion)
		s.Handle("GET /settings", settingsPages.Show)
		s.Handle("GET /settings/general", settings.General)
		s.Handle("PATCH /settings/general", settingsPages.SetTimeZone)
		s.Handle("GET /settings/tokens", settings.Tokens)
		s.Handle("POST /settings/tokens", settingsPages.NewToken)
		s.Handle("DELETE /settings/tokens/{id}", settingsPages.RevokeToken)
		s.Handle("GET /settings/cloudflare", settingsPages.CloudflareLive)
		s.Handle("PATCH /settings/cloudflare/token", settingsPages.CloudflareToken)
		s.Handle("POST /settings/cloudflare/repair", settingsPages.RepairCloudflare)
		s.Handle("PATCH /settings/port", settingsPages.SetPort)
		s.Handle("POST /settings/updates/check", settingsPages.CheckRelease)
		s.Handle("POST /settings/updates", settingsPages.StartUpdate)
		s.Handle("GET /settings/updates/{id}", settingsPages.ShowUpdate)
		s.Handle("GET /settings/storage", settings.Storage)
		s.Handle("GET /settings/storage/new", settingsPages.NewStorage)
		s.Handle("POST /settings/storage", settingsPages.CreateStorage)
		s.Handle("GET /settings/storage/{name}", settingsPages.ShowStorage)
		s.Handle("GET /settings/storage/{name}/password.txt", settingsPages.StoragePassword)
		s.Handle("POST /settings/storage/{name}/acknowledge", settingsPages.AcknowledgeStorage)
		s.Handle("POST /settings/storage/{name}/default", settingsPages.MakeDefault)
		s.Handle("GET /link", addProject.New)
		s.Handle("POST /link/access", addProject.Access)
		s.Handle("POST /link/read", addProject.Read)
		s.Handle("POST /link", addProject.Create)
		s.Handle("DELETE /link", addProject.Cancel)
	})

	rt.Scope("", web.Pipeline{signIn.Required}, func(s *web.Scope) {
		s.Handle("GET /live", a.Live.Serve)
	})
	rt.Handle("GET "+projects.ResourcesPath, func(w http.ResponseWriter, r *http.Request) error {
		return a.Resources.Serve(w, r, a.sessionValidator)
	})

	assets.Routes(rt.Mount)
	return rt
}
