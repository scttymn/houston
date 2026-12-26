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

type Refused struct{ Msg string }

func (e Refused) Error() string { return e.Msg }

type SaveResult struct {
	Project               Project
	Created               bool
	IgnoredComposeDomains bool
}

func (s Sync) Save(ctx context.Context, tx *db.Tx, base string, now time.Time) (SaveResult, error) {
	return s.save(ctx, tx, base, now, nil)
}

func (s Sync) saveForCopy(ctx context.Context, tx *db.Tx, from Project, base string, now time.Time) (SaveResult, error) {
	return s.save(ctx, tx, base, now, &from)
}

func (s Sync) save(ctx context.Context, tx *db.Tx, base string, now time.Time, copyFrom *Project) (SaveResult, error) {
	q := New(tx)
	existing, err := q.ProjectByName(ctx, s.Name)
	created := false
	var domains []string
	defaultSubdomain := true
	cloudflareAutoConfig := true
	switch {
	case err == nil:
		if err := refuseWhileDeleting(ctx, q, existing); err != nil {
			return SaveResult{}, err
		}
		domains = existing.Domains.V
		defaultSubdomain = existing.DefaultSubdomain
		cloudflareAutoConfig = existing.CloudflareAutoConfig
	case errors.Is(err, sql.ErrNoRows):
		created = true
		if copyFrom != nil {
			var raw []string
			raw, defaultSubdomain = InheritedDomains(*copyFrom, s.Name, base)
			cloudflareAutoConfig = copyFrom.CloudflareAutoConfig
			domains, err = validateSeedDomains(ctx, q, s.Name, base, raw, defaultSubdomain, copyFrom.ID)
			if err != nil {
				return SaveResult{}, err
			}
		} else {
			if s.DefaultSubdomain != nil {
				defaultSubdomain = *s.DefaultSubdomain
			}
			domains, err = validateSeedDomains(ctx, q, s.Name, base, s.Domains, defaultSubdomain, 0)
			if err != nil {
				return SaveResult{}, err
			}
		}
	default:
		return SaveResult{}, err
	}
	p, err := q.SaveSynced(ctx, SaveSyncedParams{Name: s.Name, AppService: s.AppService, Services: Names{V: s.Services},
		Domains: Names{V: domains}, DefaultSubdomain: defaultSubdomain, CloudflareAutoConfig: cloudflareAutoConfig,
		Variables: Variables{V: s.Variables}, Health: s.Health, Port: int64(s.Port),
		DeployRule: Object{V: s.DeployRule}, Volumes: Volumes{V: s.Volumes}, Databases: Databases{V: s.Databases},
		KeepAuto: int64(s.KeepAuto), KeepDeploy: int64(s.KeepDeploy), BackupSchedule: s.BackupSchedule,
		MaintenancePage: s.MaintenancePage, Details: ProjectDetails{V: s.Details}, Now: sql.NullTime{Time: now, Valid: true}})
	if err != nil {
		return SaveResult{}, err
	}
	if created {
		if states := InitialDomainStates(p, base); len(states) > 0 {
			if err := q.SetDomainStates(ctx, SetDomainStatesParams{DomainStates: DomainStates{V: states}, UpdatedAt: now, ID: p.ID}); err != nil {
				return SaveResult{}, err
			}
			p.DomainStates = DomainStates{V: states}
		}
	}
	names := p.HostNames(p.DataGeneration)
	if err := q.ReleaseProjectHosts(ctx, ReleaseProjectHostsParams{ProjectID: p.ID, Keep: names}); err != nil {
		return SaveResult{}, err
	}
	have, err := q.ProjectHostNames(ctx, p.ID)
	if err != nil {
		return SaveResult{}, err
	}
	for _, name := range names {
		if contains(have, name) {
			continue
		}
		err := q.ClaimProjectHost(ctx, ClaimProjectHostParams{ProjectID: p.ID, Name: name})
		if db.IsUnique(err) {
			owner, ownerErr := q.ProjectHostOwner(ctx, ProjectHostOwnerParams{Names: names, Project: s.Name})
			if ownerErr != nil {
				return SaveResult{}, Refused{fmt.Sprintf("another project claimed one of %s's container names; try again", s.Name)}
			}
			return SaveResult{}, Refused{fmt.Sprintf("the container name %s belongs to project %s; rename a service or the project", owner.Name, owner.Project)}
		}
		if err != nil {
			return SaveResult{}, err
		}
	}
	return SaveResult{
		Project:               p,
		Created:               created,
		IgnoredComposeDomains: !created && (len(s.Domains) > 0 || s.DefaultSubdomain != nil),
	}, nil
}

func validateSeedDomains(ctx context.Context, q *Queries, name, base string, raw []string, defaultSubdomain bool, ignoreProjectID int64) ([]string, error) {
	seed := []string{}
	for _, d := range raw {
		if contains(seed, d) {
			continue
		}
		if base != "" && d == name+"."+base {
			if defaultSubdomain {
				continue
			}
			return nil, Refused{fmt.Sprintf("%s is %s's default subdomain; omit it from domains and use default_subdomain instead", d, name)}
		}
		if base != "" {
			for _, r := range Reserved {
				if d == r+"."+base {
					return nil, Refused{fmt.Sprintf("%s is reserved for Houston", d)}
				}
			}
		}
		seed = append(seed, d)
	}
	if !defaultSubdomain && len(seed) == 0 {
		return nil, Refused{"default_subdomain requires at least one custom domain when false"}
	}
	wanted := []string{}
	if defaultSubdomain && base != "" {
		wanted = append(wanted, name+"."+base)
	}
	wanted = append(wanted, seed...)
	if len(wanted) > 0 {
		var exclude []int64
		if ignoreProjectID != 0 {
			exclude = []int64{ignoreProjectID}
		}
		owners, err := HostOwners(ctx, q, base, exclude...)
		if err != nil {
			return nil, err
		}
		for _, host := range wanted {
			if owner, ok := owners[host]; ok {
				return nil, Refused{fmt.Sprintf("%s already belongs to project %s", host, owner)}
			}
		}
	}
	return seed, nil
}

type Adopted struct {
	Project Project
}

func Adopt(ctx context.Context, tx *db.Tx, d Deploy, now time.Time) (*Adopted, error) {
	if !d.SyncPayload.Valid {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(d.SyncPayload.String), &fields); err != nil {
		return nil, err
	}
	s, errs := ParseSync(fields)
	if errs != nil {
		return nil, fmt.Errorf("its compose.yml isn't valid: %v", errs)
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT adopt"); err != nil {
		return nil, err
	}
	res, err := s.Save(ctx, tx, "", now)
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO adopt"); rollbackErr != nil {
			return nil, rollbackErr
		}
		return nil, err
	}
	_, err = tx.ExecContext(ctx, "RELEASE adopt")
	return &Adopted{Project: res.Project}, err
}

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
