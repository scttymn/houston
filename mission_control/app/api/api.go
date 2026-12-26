package api

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/live"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/appstats"
	"github.com/scttymn/houston/mission_control/app/services/backup"
	"github.com/scttymn/houston/mission_control/app/services/cfsettings"
	"github.com/scttymn/houston/mission_control/app/services/dns"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/gitremote"
	"github.com/scttymn/houston/mission_control/app/services/port"
	"github.com/scttymn/houston/mission_control/app/services/release"
	"github.com/scttymn/houston/mission_control/app/services/serverupdate"
	"github.com/scttymn/houston/mission_control/app/services/systemstatus"
	"github.com/scttymn/houston/mission_control/app/services/volumes"
)

type Controller struct {
	DB               *db.DB
	Log              *slog.Logger
	Cloudflare       string
	Services         dns.Services
	Tools            string
	Live             *live.Hub
	KnownHosts       string
	Backup, Snapshot models.Enqueuer[models.BackupArgs]
	Check            interface {
		Enqueue(ctx context.Context, a models.CheckArgs) (int64, error)
	}
	Limits       *web.Limits
	DockerCLI    dockercmd.Downloader
	SnapshotList *backup.Snapshots
	Refs         models.RefReader
	Git          gitremote.Git
	Delete       interface {
		Enqueue(ctx context.Context, a models.DeletionArgs) (int64, error)
	}
	CopyCleanUp interface {
		Enqueue(ctx context.Context, a models.CopyArgs) (int64, error)
	}
	Updater      serverupdate.Updater
	FollowUpdate interface {
		EnqueueIn(ctx context.Context, a models.UpdateArgs, d time.Duration) (int64, error)
	}
	Port               *port.Port
	Release            release.Checker
	Stats              *appstats.Stats
	CloudflareSettings *cfsettings.Settings
	SystemStatus       *systemstatus.Status
}

func (c Controller) placement() volumes.Placement {
	return volumes.Placement{DB: c.DB, Docker: c.DockerCLI, Tools: c.Tools}
}

func sqlNumber(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }

func sqlTime(t time.Time) sql.NullTime { return sql.NullTime{Time: t, Valid: true} }
