package app

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/netip"
	"strings"

	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/projects"
)

func (a *App) proxies() web.Proxies {
	p := web.Proxies{Trusted: []netip.Prefix{}, ClientIP: "Cf-Connecting-Ip"}
	if a.TunnelHost != "" {
		p.Names = []string{a.TunnelHost}
	}
	return p
}

func (a *App) hooksHost(r *http.Request) bool {
	base, err := models.New(a.DB.Read).InstallationBaseDomain(r.Context())
	return err == nil && web.RequestHost(r) == "hooks."+strings.ToLower(base)
}

func (a *App) appHost(r *http.Request) bool {
	p, err := projects.ForHost(r.Context(), models.New(a.DB.Read), strings.ToLower(web.RequestHost(r)))
	return err == nil && p != nil
}

func Identity(secretKeyBase string) string {
	key, err := pbkdf2.Key(sha256.New, secretKeyBase, []byte("houston/identity"), 1000, 16)
	if err != nil {
		panic(err)
	}
	return hex.EncodeToString(key)
}

func (a *App) ping(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, err := io.WriteString(w, a.Identity)
	return err
}

func notFound(w http.ResponseWriter, r *http.Request) error {
	w.WriteHeader(http.StatusNotFound)
	return nil
}
