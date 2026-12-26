package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/scttymn/gantry/auth"
	"github.com/scttymn/gantry/token"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/projects"
	"github.com/scttymn/houston/mission_control/app/sessions"
	"github.com/scttymn/houston/mission_control/app/setup"
	"github.com/scttymn/houston/mission_control/app/shared/layout"
)

const (
	SessionIdle     = 14 * 24 * time.Hour
	SessionLifetime = 30 * 24 * time.Hour
)

const (
	failuresEveryone = 50
	failuresWindow   = 3 * time.Minute
)

func throughTunnel(r *http.Request) bool { return r.Header.Get("Cf-Ray") != "" }

func (a *App) sessionValidator(r *http.Request) (projects.SessionCheck, error) {
	c, err := r.Cookie("session_id")
	if err != nil || c.Value == "" {
		return nil, nil
	}
	digest := token.Digest(c.Value)
	bound := "direct"
	if throughTunnel(r) {
		bound = "tunnel"
	}
	check := func(ctx context.Context) (bool, error) {
		s, err := models.New(a.DB.Read).SessionByDigest(ctx, digest)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if s.BoundTo != bound {
			return false, nil
		}
		now := time.Now()
		return now.Before(s.CreatedAt.Add(SessionLifetime)) && now.Before(s.LastSeenAt.Add(SessionIdle)), nil
	}
	valid, err := check(r.Context())
	if err != nil || !valid {
		return nil, err
	}
	return check, nil
}

func (a *App) signIn() *auth.Auth {
	return &auth.Auth{DB: a.DB, Signer: a.Signer, Log: a.Log, Limits: &a.Limits, Cookie: "session_id",
		Paths: auth.Paths{Login: "/sign-in", Logout: "/session", AfterLogin: "/"},
		Views: auth.Views{Login: func(w http.ResponseWriter, r *http.Request, p auth.Page) error {
			return web.Render(w, r, http.StatusOK, sessions.New(p, ""))
		}},
		Idle: SessionIdle, Lifetime: SessionLifetime,
		Bind: func(r *http.Request) string {
			if throughTunnel(r) {
				return "tunnel"
			}
			return "direct"
		},
		Attempt: func(r *http.Request) bool {
			return !throughTunnel(r) || a.Limits.Count("sign-in:failed", time.Now()) < failuresEveryone
		},
		Failed: func(r *http.Request, _ string) {
			if throughTunnel(r) {
				a.Limits.Allow("sign-in:failed", failuresEveryone, failuresWindow, time.Now())
			}
		},
	}
}

func (a *App) firstRun(w http.ResponseWriter, r *http.Request) error {
	set, err := models.New(a.DB.Read).UserExists(r.Context())
	if err != nil || set {
		return err
	}
	http.Redirect(w, r, "/setup", http.StatusFound)
	return nil
}

func (a *App) nextStep(w http.ResponseWriter, r *http.Request) error {
	step, err := setup.NextStep(r.Context(), a.DB)
	if err != nil || step == "" {
		return err
	}
	http.Redirect(w, r, step, http.StatusFound)
	return nil
}

func (a *App) page(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	q := models.New(a.DB.Read)
	inst, err := q.CurrentInstallation(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	web.SetZone(r, inst.Zone())
	web.Set(r, layout.ChromeKey, a.chrome(ctx, r, inst))
	return nil
}

func (a *App) chrome(ctx context.Context, r *http.Request, inst models.Installation) layout.Chrome {
	c := layout.Chrome{SignedIn: true, Version: a.Version}
	q := models.New(a.DB.Read)
	ready, err := q.DefaultStorageReady(ctx)
	if err != nil || !inst.CloudflareConnectedAt.Valid || !ready {
		return c
	}
	now := time.Now()
	s := &layout.Status{Tunnel: a.SystemStatus.Tunnel(ctx, inst, now).Go(), Registry: a.SystemStatus.RegistryUp(ctx, now),
		Clock: web.Local(r, now).Format("15:04 MST")}
	if a.Runners > 0 {
		live, _ := q.LiveRunners(ctx, now.Add(-time.Minute))
		s.Runners, s.Expected = int(live), a.Runners
	}
	c.Status = s
	return c
}
