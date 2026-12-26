package models

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
)

const (
	// LogCap is how much of a deploy's log Houston keeps: its first 4 MiB.
	LogCap = 4 << 20
	// ChunkCap is the most a report may add to it at once.
	ChunkCap = 256 << 10
	// Switched is the step a runner reports once Kamal has switched traffic
	// to the new version. A restore removes the old generation only after
	// Mission Control has taken it.
	Switched = "Clean up"

	truncated = "\n[log truncated: Houston keeps the first 4 MiB of a deploy's log]\n"
)

// Progress is one report of houston deploy's: what it sets (nil: nothing).
type Progress struct {
	Step, Log, Status, Error, ProposedName *string
}

// Reported is what a report did: the deploy as it is now, what was added
// to its log (what's past the cap isn't), and a restore's kept compose.yml
// if its switch applied it.
type Reported struct {
	Deploy         Deploy
	Appended       string
	Adopted        *Adopted
	Switched       bool
	DefaultRetired bool
	HostsChanged   bool
	// CleanUp is a copy whose new project goes: its deploy failed before
	// it took any host over.
	CleanUp int64
}

// Report applies p to d, in tx; the caller has checked, in tx, that d is
// the reporter's and still in flight. Past the switch (or GO, should that
// report have been lost), a restore's generation is the one serving: every
// deploy from now uses it, and its compose.yml describes the project.
func Report(ctx context.Context, tx *db.Tx, d Deploy, p Progress, now time.Time) (Reported, error) {
	q := New(tx)
	set := func(field *string, v *string) {
		if v != nil {
			*field = *v
		}
	}
	set(&d.Step, p.Step)
	set(&d.Error, p.Error)
	set(&d.ProposedName, p.ProposedName)
	if p.Status != nil {
		d.Status = *p.Status
		d.FinishedAt = sql.NullTime{Time: now, Valid: true}
	}
	d, err := q.SaveProgress(ctx, SaveProgressParams{Step: d.Step, Error: d.Error, ProposedName: d.ProposedName, Status: d.Status,
		FinishedAt: d.FinishedAt, HeartbeatAt: now, UpdatedAt: now, ID: d.ID})
	if err != nil {
		return Reported{}, err
	}
	out := Reported{Deploy: d}
	if p.Status != nil {
		if out.CleanUp, err = SettleCopy(ctx, New(tx), d, now); err != nil {
			return Reported{}, err
		}
	}
	if (p.Step != nil && *p.Step == Switched) || (p.Status != nil && *p.Status == "go") {
		out.Switched = true
		if err := q.MarkSwitched(ctx, MarkSwitchedParams{SwitchedAt: sql.NullTime{Time: now, Valid: true}, ID: d.ID}); err != nil {
			return Reported{}, err
		}
		if d.Restore() {
			// Only ever forward, in one statement: no stale read of the project.
			moved, err := q.MoveGenerationForward(ctx, MoveGenerationForwardParams{ID: d.ProjectID, Generation: d.Generation, Now: now})
			if err != nil {
				return Reported{}, err
			}
			if moved == 1 {
				// One that can't be applied is logged by the caller, never
				// failed: it's past the switch, and the next deploy's sync
				// applies its own.
				out.Adopted, _ = Adopt(ctx, tx, d, now)
			}
		} else {
			if d.DefaultSubdomainOff() {
				retired, err := q.RetireDefaultSubdomain(ctx, RetireDefaultSubdomainParams{UpdatedAt: now, ID: d.ProjectID})
				if err != nil {
					return Reported{}, err
				}
				out.DefaultRetired = retired == 1
				out.HostsChanged = out.DefaultRetired
			} else if d.DefaultSubdomainOn() {
				kept, err := q.KeepDefaultSubdomainRetiring(ctx, KeepDefaultSubdomainRetiringParams{UpdatedAt: now, ID: d.ProjectID})
				if err != nil {
					return Reported{}, err
				}
				out.HostsChanged = kept == 1
			}
			if deployedDomains, ok := d.DeployedDomains(); ok {
				reconciled, err := reconcileRetiringDomains(ctx, q, d.ProjectID, deployedDomains, now)
				if err != nil {
					return Reported{}, err
				}
				out.HostsChanged = out.HostsChanged || reconciled
			}
		}
	}
	if p.Log != nil && *p.Log != "" {
		size, err := q.LogSize(ctx, d.ID)
		if err != nil {
			return Reported{}, err
		}
		if size < LogCap {
			piece := *p.Log
			if room := LogCap - int(size); len(piece) > room {
				piece = strings.ToValidUTF8(piece[:room], "") + truncated
			}
			if err := q.AppendLog(ctx, AppendLogParams{Log: piece, ID: d.ID}); err != nil {
				return Reported{}, err
			}
			out.Appended = piece
		}
	}
	return out, nil
}

func reconcileRetiringDomains(ctx context.Context, q *Queries, projectID int64, deployedDomains []string, now time.Time) (bool, error) {
	project, err := q.ProjectByID(ctx, projectID)
	if err != nil {
		return false, err
	}
	base, err := q.InstallationBaseDomain(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	defaultHost := ""
	if base != "" {
		defaultHost = project.Host(base)
	}
	next := map[string]RetiringDomainState{}
	for d := range project.RetiringDomains.V {
		if d == defaultHost || contains(project.Domains.V, d) {
			continue
		}
		next[d] = DomainRemoving
	}
	for _, d := range deployedDomains {
		if d == defaultHost || contains(project.Domains.V, d) {
			continue
		}
		next[d] = DomainRetiring
	}
	if maps.Equal(project.RetiringDomains.V, next) {
		return false, nil
	}
	after := project
	after.RetiringDomains = RetiringDomains{V: next}
	liveChanged := !slices.Equal(project.RetiringDomainNames(base), after.RetiringDomainNames(base))
	return liveChanged, q.SetRetiringDomains(ctx, SetRetiringDomainsParams{
		RetiringDomains: RetiringDomains{V: next},
		UpdatedAt:       now,
		ID:              project.ID,
	})
}
