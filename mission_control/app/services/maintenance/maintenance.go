package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/cloudflare"
	"github.com/scttymn/houston/mission_control/app/services/dns"
)

type Failed string

func (f Failed) Error() string { return string(f) }

const MessageMax = 500

var toggles sync.Mutex

type Switch struct {
	DB         *db.DB
	Services   dns.Services
	Cloudflare string
	Provider   func(models.Installation) dns.Provider
}

func (s Switch) provider(inst models.Installation) dns.Provider {
	if s.Provider != nil {
		return s.Provider(inst)
	}
	return dns.DNS{Installation: inst, API: s.Cloudflare}
}

func (s Switch) On(ctx context.Context, p models.Project, by, message string, now time.Time) (models.Project, error) {
	if len([]rune(message)) > MessageMax {
		return p, models.Refused{Msg: "Maintenance message is too long (maximum is 500 characters)"}
	}
	return s.toggle(ctx, p, models.SetMaintenanceParams{MaintenanceSince: sql.NullTime{Time: now, Valid: true}, MaintenanceBy: by,
		MaintenanceMessage: message, UpdatedAt: now, ID: p.ID})
}

func (s Switch) Off(ctx context.Context, p models.Project, now time.Time) (models.Project, error) {
	return s.toggle(ctx, p, models.SetMaintenanceParams{UpdatedAt: now, ID: p.ID})
}

func (s Switch) toggle(ctx context.Context, p models.Project, change models.SetMaintenanceParams) (models.Project, error) {
	q := models.New(s.DB.Read)
	inst, err := q.CurrentInstallation(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	prov := s.provider(inst)
	if !prov.Configured() {
		return p, Failed("Cloudflare isn't connected, so there's no tunnel to route through")
	}
	toggles.Lock()
	defer toggles.Unlock()
	if p, err = q.ProjectByID(ctx, p.ID); err != nil {
		return p, err
	}
	if change.MaintenanceSince.Valid && p.MaintenanceSince.Valid {
		change.MaintenanceSince = p.MaintenanceSince
	}
	before := models.SetMaintenanceParams{MaintenanceSince: p.MaintenanceSince, MaintenanceBy: p.MaintenanceBy, MaintenanceMessage: p.MaintenanceMessage,
		UpdatedAt: p.UpdatedAt, ID: p.ID}
	write := models.New(s.DB.Write)
	if err := write.SetMaintenance(ctx, change); err != nil {
		return p, err
	}
	if err := prov.PushRoutes(ctx, q, s.Services); err != nil {
		if rollback := write.SetMaintenance(ctx, before); rollback != nil {
			return p, rollback
		}
		var cf *cloudflare.Error
		if errors.As(err, &cf) {
			return p, Failed("Cloudflare said no: " + cf.Msg)
		}
		return p, err
	}
	return q.ProjectByID(ctx, p.ID)
}
