package models

import (
	"context"
	"database/sql"
	"time"

	"github.com/scttymn/gantry/db"
)

const DomainLeaseTTL = 5 * time.Minute

type DomainLease struct {
	ProjectID int64
	Token     string
}

type InitDNSArgs struct {
	ProjectID int64 `json:"project_id"`
}

func AcquireDomainLease(ctx context.Context, q *Queries, projectID int64, now time.Time) (DomainLease, bool, error) {
	token := NewToken()
	utc := now.UTC()
	n, err := q.TakeDomainLease(ctx, TakeDomainLeaseParams{
		Token:     token,
		ExpiresAt: sql.NullTime{Time: utc.Add(DomainLeaseTTL), Valid: true},
		ID:        projectID,
		Now:       sql.NullTime{Time: utc, Valid: true},
	})
	if err != nil {
		return DomainLease{}, false, err
	}
	if n != 1 {
		return DomainLease{}, false, nil
	}
	return DomainLease{ProjectID: projectID, Token: token}, true, nil
}

func ReleaseDomainLease(d *db.DB, lease DomainLease) error {
	if lease.Token == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return New(d.Write).ReleaseDomainLease(ctx, ReleaseDomainLeaseParams{
		ID:    lease.ProjectID,
		Token: lease.Token,
	})
}

func RefuseIfDomainLeased(ctx context.Context, q *Queries, p Project, now time.Time) error {
	leased, err := q.HasActiveDomainLease(ctx, HasActiveDomainLeaseParams{
		ID:  p.ID,
		Now: sql.NullTime{Time: now.UTC(), Valid: true},
	})
	if err != nil {
		return err
	}
	if leased {
		return Refused{p.Name + "'s domains are being updated; try again in a moment"}
	}
	return nil
}
