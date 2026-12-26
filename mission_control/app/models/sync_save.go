package models

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/scttymn/gantry/db"
)

// Refused is a sync that can't be applied, in words for the person
// deploying.
type Refused struct{ Msg string }

func (e Refused) Error() string { return e.Msg }

// Save saves the project and claims the container names it owns, in tx. A name
// another project owns is Refused, and tx should be rolled back.
func (s Sync) Save(ctx context.Context, tx *db.Tx, base string, now time.Time) (Project, error) {
	return s.save(ctx, tx, base, now, false)
}

func (s Sync) save(ctx context.Context, tx *db.Tx, base string, now time.Time, switched bool) (Project, error) {
	q := New(tx)
	existing, err := q.ProjectByName(ctx, s.Name)
	existingFound := err == nil
	switch {
	case existingFound:
		if err := refuseWhileDeleting(ctx, q, existing); err != nil {
			return Project{}, err
		}
	case !errors.Is(err, sql.ErrNoRows):
		return Project{}, err
	}
	var served bool
	if !switched && existingFound {
		if served, err = q.ProjectHasServed(ctx, existing.ID); err != nil {
			return Project{}, err
		}
	}
	defaultSubdomain := DefaultSubdomainOff
	switch {
	case s.DefaultSubdomain:
		defaultSubdomain = DefaultSubdomainOn
	case !switched && existingFound && existing.DefaultSubdomainLive() && served:
		defaultSubdomain = DefaultSubdomainRetiring
	}
	retiring := nextRetiringDomains(existing, existingFound, s.Name, base, s.Domains, served, switched)
	p, err := q.SaveSynced(ctx, SaveSyncedParams{Name: s.Name, AppService: s.AppService, Services: Names{V: s.Services},
		DefaultSubdomain: defaultSubdomain, Domains: Names{V: s.Domains}, RetiringDomains: RetiringDomains{V: retiring},
		Variables: Variables{V: s.Variables}, Health: s.Health, Port: int64(s.Port),
		DeployRule: Object{V: s.DeployRule}, Volumes: Volumes{V: s.Volumes}, Databases: Databases{V: s.Databases},
		KeepAuto: int64(s.KeepAuto), KeepDeploy: int64(s.KeepDeploy), BackupSchedule: s.BackupSchedule,
		MaintenancePage: s.MaintenancePage, Details: ProjectDetails{V: s.Details}, Now: sql.NullTime{Time: now, Valid: true}})
	if err != nil {
		return Project{}, err
	}
	names := p.HostNames(p.DataGeneration)
	if err := q.ReleaseProjectHosts(ctx, ReleaseProjectHostsParams{ProjectID: p.ID, Keep: names}); err != nil {
		return Project{}, err
	}
	have, err := q.ProjectHostNames(ctx, p.ID)
	if err != nil {
		return Project{}, err
	}
	for _, name := range names {
		if contains(have, name) {
			continue
		}
		err := q.ClaimProjectHost(ctx, ClaimProjectHostParams{ProjectID: p.ID, Name: name})
		if db.IsUnique(err) {
			owner, ownerErr := q.ProjectHostOwner(ctx, ProjectHostOwnerParams{Names: names, Project: s.Name})
			if ownerErr != nil {
				return Project{}, Refused{fmt.Sprintf("another project claimed one of %s's container names; try again", s.Name)}
			}
			return Project{}, Refused{fmt.Sprintf("the container name %s belongs to project %s; rename a service or the project", owner.Name, owner.Project)}
		}
		if err != nil {
			return Project{}, err
		}
	}
	return p, nil
}

func nextRetiringDomains(existing Project, existingFound bool, name, base string, nextDomains []string, served, switched bool) map[string]RetiringDomainState {
	out := map[string]RetiringDomainState{}
	if !existingFound || (!served && !switched) {
		return out
	}
	defaultHost := ""
	if base != "" {
		defaultHost = name + "." + base
	}
	for d, state := range existing.RetiringDomains.V {
		if d == defaultHost || contains(nextDomains, d) {
			continue
		}
		if switched {
			out[d] = DomainRemoving
		} else {
			out[d] = state
		}
	}
	for _, d := range existing.Domains.V {
		if d == defaultHost || contains(nextDomains, d) {
			continue
		}
		if switched {
			out[d] = DomainRemoving
		} else {
			out[d] = DomainRetiring
		}
	}
	return out
}

// Adopted is a restore's kept compose.yml, applied: the project as it saved it,
// for DNS after the commit.
type Adopted struct {
	Project Project
}

// Adopt applies the compose.yml a restore's check sync kept (the project's
// config and container names), in a savepoint of tx: one that can't be
// applied (another project took one of its names) is its error, and leaves
// tx as it was, for it's applied past the switch and a failed report would
// leave the restore to go stale while it serves. Nil without one.
func Adopt(ctx context.Context, tx *db.Tx, d Deploy, now time.Time) (*Adopted, error) {
	if !d.SyncPayload.Valid {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(d.SyncPayload.String), &fields); err != nil {
		return nil, err
	}
	base, err := New(tx).InstallationBaseDomain(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	s, errs := ParseSync(fields, base)
	if errs != nil {
		return nil, fmt.Errorf("its compose.yml isn't valid: %v", errs)
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT adopt"); err != nil {
		return nil, err
	}
	p, err := s.save(ctx, tx, base, now, true)
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO adopt"); rollbackErr != nil {
			return nil, rollbackErr
		}
		return nil, err
	}
	_, err = tx.ExecContext(ctx, "RELEASE adopt")
	return &Adopted{Project: p}, err
}

// CatchUp moves p forward to the generation kamal-proxy serves (observed,
// at commit sha, as a runner read it) after a restore that switched but
// never said so: the restore that built it is marked switched, and its
// kept compose.yml applied. It's what it applied, or nil; adoptErr is why
// a kept one wasn't, for the log.
func CatchUp(ctx context.Context, d *db.DB, p Project, observed int, sha string, now time.Time) (adopted *Adopted, adoptErr error, err error) {
	if observed == 0 || sha == "" {
		return nil, nil, nil
	}
	restore, err := New(d.Read).RestoreServing(ctx, RestoreServingParams{ProjectID: p.ID, Generation: int64(observed), Sha: sha})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	err = d.Tx(ctx, func(tx *db.Tx) error {
		q := New(tx)
		moved, err := q.MoveGenerationForward(ctx, MoveGenerationForwardParams{ID: p.ID, Generation: int64(observed), Now: now})
		if err != nil || moved != 1 {
			return err
		}
		if err := q.MarkSwitched(ctx, MarkSwitchedParams{SwitchedAt: sql.NullTime{Time: now, Valid: true}, ID: restore.ID}); err != nil {
			return err
		}
		adopted, adoptErr = Adopt(ctx, tx, restore, now)
		return nil
	})
	return adopted, adoptErr, err
}

// Secrets are p's secrets' values, by key.
func Secrets(ctx context.Context, q *Queries, projectID int64) (map[string]string, error) {
	rows, err := q.ProjectSecrets(ctx, projectID)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, r := range rows {
		values[r.Key] = r.Value.Reveal()
	}
	return values, nil
}
