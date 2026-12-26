package projects

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/a-h/templ"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
)

func MaintenanceHTML(p models.Project, message string) string {
	if p.MaintenancePage == "" {
		return ""
	}
	return strings.NewReplacer("{{project}}", templ.EscapeString(p.Name), "{{message}}", templ.EscapeString(message)).Replace(p.MaintenancePage)
}

func ForHost(ctx context.Context, q *models.Queries, host string) (*models.Project, error) {
	base, err := q.InstallationBaseDomain(ctx)
	if err != nil || base == "" || host == "admin."+base || host == "hooks."+base {
		return nil, nil
	}
	projects, err := q.Projects(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		for _, h := range p.Hostnames(base) {
			if h == host {
				return &p, nil
			}
		}
	}
	return nil, nil
}

func writeMaintenance(w http.ResponseWriter, r *http.Request, p models.Project, message string, status int) error {
	if html := MaintenanceHTML(p, message); html != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_, err := io.WriteString(w, html)
		return err
	}
	return web.Render(w, r, status, MaintenancePage(p, message))
}

func (c Controller) ShowMaintenance(w http.ResponseWriter, r *http.Request) error {
	p, err := ForHost(r.Context(), models.New(c.DB.Read), strings.ToLower(web.RequestHost(r)))
	if err != nil {
		return err
	}
	if p == nil || !p.MaintenanceSince.Valid {
		w.WriteHeader(http.StatusNotFound)
		return nil
	}
	w.Header().Set("Retry-After", "60")
	w.Header().Set("Cache-Control", "no-store")
	return writeMaintenance(w, r, *p, p.MaintenanceMessage, http.StatusServiceUnavailable)
}

func (c Controller) PreviewMaintenance(w http.ResponseWriter, r *http.Request) error {
	p, err := c.project(r)
	if err != nil {
		return err
	}
	message := p.MaintenanceMessage
	if message == "" {
		message = "(your message)"
	}
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "no-store")
	return writeMaintenance(w, r, p, message, http.StatusOK)
}
