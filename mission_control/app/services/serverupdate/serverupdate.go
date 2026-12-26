package serverupdate

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
	"github.com/scttymn/houston/mission_control/app/services/owncontainer"
)

//go:embed update-helper.sh
var script string

const (
	Helper   = "houston-update"
	Long     = 20 * time.Minute
	logLines = "500"
)

type Refused string

func (r Refused) Error() string { return string(r) }

type Updater struct {
	DB                         *db.DB
	Docker                     dockercmd.Runner
	Own                        owncontainer.Own
	Version                    string
	Repo, RunnerImage, Runners string
	Log                        *slog.Logger
}

func (u Updater) Start(ctx context.Context, version string, now time.Time) (models.ServerUpdate, error) {
	from := u.Version
	if !models.IsRelease(from) {
		return models.ServerUpdate{}, Refused("this server runs " + from + ", not a release, so it updates from where it was built")
	}
	q := models.New(u.DB.Read)
	to := version
	if to == "" {
		inst, err := q.CurrentInstallation(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return models.ServerUpdate{}, err
		}
		to = inst.LatestRelease
	}
	switch {
	case to == "":
		return models.ServerUpdate{}, Refused("no newer release is known yet")
	case !models.IsRelease(to):
		return models.ServerUpdate{}, Refused(truncate(to, 40) + " isn't a release (vX.Y.Z)")
	case models.NewerRelease(from, to) == "" && version == "":
		return models.ServerUpdate{}, Refused("this server already runs the latest release (" + from + ")")
	case models.NewerRelease(from, to) == "":
		return models.ServerUpdate{}, Refused(to + " isn't newer than " + from + ", which this server runs")
	}
	if current, err := q.RunningUpdate(ctx); err == nil {
		return models.ServerUpdate{}, Refused("the update to " + current.ToVersion + " is already running")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return models.ServerUpdate{}, err
	}
	_, dir := u.Own.ComposeFile(ctx)
	if dir == "" {
		return models.ServerUpdate{}, Refused("can't update from here: this Mission Control wasn't started by Houston's installer")
	}
	if u.RunnerImage == "" {
		return models.ServerUpdate{}, Refused("can't update from here yet: run the installer once more (it tells Mission Control the runner image to do it with)")
	}

	update, err := models.New(u.DB.Write).StartUpdate(ctx, models.StartUpdateParams{ToVersion: to, FromVersion: from, StartedAt: now})
	if db.IsUnique(err) {
		return update, Refused("another update was just started")
	}
	if err != nil {
		return update, err
	}
	if err := u.run(ctx, to, from, dir, now); err != nil {
		if deleteErr := models.New(u.DB.Write).DeleteUpdate(context.WithoutCancel(ctx), update.ID); deleteErr != nil {
			return update, deleteErr
		}
		return update, err
	}
	u.Log.Info("updating", "to", to, "from", from, "helper", Helper)
	return update, nil
}

func (u Updater) run(ctx context.Context, to, from, dir string, now time.Time) error {
	q := models.New(u.DB.Read)
	if d, err := q.FirstBusyDeploy(ctx); err == nil {
		what := "deploy"
		if d.Kind == "restore" {
			what = "restore"
		}
		return Refused(fmt.Sprintf("%s #%d of %s is %s; update when it's done", what, d.Number, d.Project, strings.ReplaceAll(d.Status, "_", " ")))
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if r, err := q.FirstBusyRun(ctx); err == nil {
		what := "a backup"
		if r.Operation == "restore" {
			what = "a restore"
		}
		return Refused(fmt.Sprintf("%s of %s is %s; update when it's done", what, r.Project, r.Status))
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if project, err := q.FirstActiveDomainLease(ctx, sql.NullTime{Time: now.UTC(), Valid: true}); err == nil {
		return Refused(fmt.Sprintf("%s's domains are being updated; update when it's done", project))
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	u.Docker.Run(ctx, []string{"rm", Helper}, dockercmd.Opts{Timeout: 10 * time.Second})
	ran := u.Docker.Run(ctx, []string{"run", "-d", "--name", Helper, "--privileged", "--pid=host", "--user", "0",
		"-e", "HOUSTON_UPDATE_TO=" + to, "-e", "HOUSTON_UPDATE_FROM=" + from, "-e", "HOUSTON_REPO=" + u.Repo,
		"-e", "HOUSTON_DIR=" + dir, "-e", "HOUSTON_RUNNERS=" + u.Runners,
		"--entrypoint", "sh", u.RunnerImage, "-c", script}, dockercmd.Opts{Timeout: 30 * time.Second})
	if !ran.OK {
		lines := strings.Split(strings.TrimSpace(ran.Output), "\n")
		return Refused("couldn't start the update: " + strings.TrimSpace(lines[len(lines)-1]))
	}
	return nil
}

func (u Updater) Settle(ctx context.Context, now time.Time) (changed bool, err error) {
	update, err := models.New(u.DB.Read).RunningUpdate(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	state := u.Docker.Run(ctx, []string{"inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", Helper}, dockercmd.Opts{Timeout: 10 * time.Second})
	var result, log string
	switch {
	case state.OK:
		fields := strings.Fields(state.Output)
		if len(fields) < 2 || (fields[0] != "exited" && fields[0] != "dead") {
			moved, err := u.follow(ctx, update, now)
			if update.StartedAt.Before(now.Add(-Long)) {
				u.Log.Warn(fmt.Sprintf("the update to %s has run for %d minutes; see docker logs %s on the server",
					update.ToVersion, int(now.Sub(update.StartedAt).Minutes()), Helper))
			}
			return moved, err
		}
		var code int
		fmt.Sscan(fields[1], &code)
		logs := u.Docker.Run(ctx, []string{"logs", "--tail", logLines, Helper}, dockercmd.Opts{Timeout: 10 * time.Second})
		result, log = u.outcome(update, code, logs.Output)
	case noSuchContainer.MatchString(state.Output):
		result, log = "no_go", "The update helper ("+Helper+") is gone, so how the update went is unknown."
	default:
		u.Log.Warn("couldn't check the update", "to", update.ToVersion, "err", strings.TrimSpace(state.Output))
		return false, nil
	}
	written, err := models.New(u.DB.Write).SettleUpdate(ctx, models.SettleUpdateParams{Status: result, Log: log,
		Now: sql.NullTime{Time: now, Valid: true}, ID: update.ID})
	if err != nil || written != 1 {
		return false, err
	}
	if result == "go" {
		u.Log.Info("the update: "+result, "to", update.ToVersion)
	} else {
		u.Log.Warn("the update: "+result, "to", update.ToVersion)
	}
	return true, nil
}

var noSuchContainer = regexp.MustCompile(`(?i)no such (object|container)`)

func (u Updater) follow(ctx context.Context, update models.ServerUpdate, now time.Time) (moved bool, err error) {
	ran := u.Docker.Run(ctx, []string{"logs", "--tail", logLines, Helper}, dockercmd.Opts{Timeout: 10 * time.Second})
	if !ran.OK {
		return false, nil
	}
	step := update.Step
	lines := strings.Split(ran.Output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "==> ") {
			step = StepName(lines[i])
			break
		}
	}
	moved = step != update.Step
	if !moved && ran.Output == update.Log {
		return false, nil
	}
	return moved, models.New(u.DB.Write).FollowUpdate(ctx, models.FollowUpdateParams{Step: step, Log: ran.Output, UpdatedAt: now, ID: update.ID})
}

func (u Updater) outcome(update models.ServerUpdate, code int, log string) (string, string) {
	switch code {
	case 0:
		if u.Version == update.ToVersion {
			return "go", log
		}
		return "no_go", log + "The installer finished, but Mission Control runs " + u.Version + ".\n"
	case 3:
		return "rolled_back", log
	}
	return "no_go", log
}

func StepName(line string) string {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "==> "), "houston update: "))
	if len(s) > 0 && s[0] >= 'a' && s[0] <= 'z' && (len(s) == 1 || s[1] < '0' || s[1] > '9') {
		s = strings.ToUpper(s[:1]) + s[1:]
	}
	return truncate(s, 120)
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-3]) + "..."
}
