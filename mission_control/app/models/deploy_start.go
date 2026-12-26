package models

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/scttymn/gantry/db"
)

const RegistryCleanupStale = 30 * time.Minute

type Busy struct{ Deploy Deploy }

func (e Busy) Error() string {
	return fmt.Sprintf("deploy #%d is in flight (last heard from %s)", e.Deploy.Number, e.Deploy.HeartbeatAt.UTC().Format(time.RFC3339))
}

var ErrRegistryBusy = errors.New("Houston is cleaning its registry; try again in a minute")

type Invalid []string

func (e Invalid) Error() string { return sentence(e) }

func sentence(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}

var shaFormat = regexp.MustCompile(`^[0-9a-f]{40}$`)

func validCommit(sha, ref string) error {
	var errs Invalid
	if !shaFormat.MatchString(sha) {
		errs = append(errs, "Sha must be a full commit SHA (40 lowercase hex characters)")
	}
	if strings.TrimSpace(ref) == "" {
		errs = append(errs, "Ref can't be blank")
	} else if utf8.RuneCountInString(ref) > 255 {
		errs = append(errs, "Ref is too long (maximum is 255 characters)")
	}
	if errs != nil {
		return errs
	}
	return nil
}

func NewToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

type Started struct {
	Deploy      Deploy
	Project     Project
	Token       string
	TookOver    int64
	CleanUp     []int64
	AbandonedGo []int64
}

func StartDeploy(ctx context.Context, tx *db.Tx, p Project, sha, ref string, now time.Time) (Started, error) {
	q := New(tx)
	fresh, err := q.ProjectByID(ctx, p.ID)
	if err != nil {
		return Started{}, err
	}
	p = fresh
	if err := refuseWhileDeleting(ctx, q, p); err != nil {
		return Started{}, err
	}
	if err := RefuseIfDomainLeased(ctx, q, p, now); err != nil {
		return Started{}, err
	}
	cleaning, err := q.RegistryCleaning(ctx, sql.NullTime{Time: now.Add(-RegistryCleanupStale), Valid: true})
	if err != nil {
		return Started{}, err
	}
	if cleaning {
		return Started{}, ErrRegistryBusy
	}
	var tookOver, cleanUp int64
	var abandonedGo bool
	current, err := q.DeployInFlight(ctx, p.ID)
	switch {
	case err == nil && current.HeartbeatAt.After(now.Add(-StaleAfter)):
		return Started{}, Busy{Deploy: current}
	case err == nil:
		if cleanUp, abandonedGo, err = abandon(ctx, q, current, now); err != nil {
			return Started{}, err
		}
		tookOver = current.Number
	case !errors.Is(err, sql.ErrNoRows):
		return Started{}, err
	}
	if err := validCommit(sha, ref); err != nil {
		return Started{}, err
	}
	number, err := q.NextDeployNumber(ctx, p.ID)
	if err != nil {
		return Started{}, err
	}
	token := NewToken()
	d, err := q.CreateDeploy(ctx, CreateDeployParams{ProjectID: p.ID, Number: number, Kind: "deploy", Status: "in_flight", Sha: sha, Ref: ref,
		Generation: p.DataGeneration, TokenDigest: Digest(token), HeartbeatAt: now})
	if err != nil {
		return Started{}, err
	}
	started := Started{Deploy: d, Project: p, Token: token, TookOver: tookOver}
	if cleanUp != 0 {
		started.CleanUp = []int64{cleanUp}
	}
	if abandonedGo {
		started.AbandonedGo = []int64{p.ID}
	}
	return started, nil
}

func abandon(ctx context.Context, q *Queries, d Deploy, now time.Time) (cleanUp int64, finishedGo bool, err error) {
	finishGO := d.SwitchedAt.Valid
	if finishGO && d.Kind == "copy" {
		c, err := q.CopyByDeploy(ctx, sql.NullInt64{Int64: d.ID, Valid: true})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
		if err == nil && !c.HandedOverAt.Valid {
			finishGO = false
		}
	}
	heard := "no word from houston deploy since " + d.HeartbeatAt.UTC().Format(time.RFC3339)
	if finishGO {
		d.Status, d.Error = "go", heard+" after traffic had switched; the new version is serving"
		if _, err := q.SaveProgress(ctx, SaveProgressParams{Step: d.Step, Error: d.Error, ProposedName: d.ProposedName, Status: "go",
			FinishedAt: sql.NullTime{Time: now, Valid: true}, HeartbeatAt: now, UpdatedAt: now, ID: d.ID}); err != nil {
			return 0, false, err
		}
		cleanUp, err = SettleCopy(ctx, q, d, now)
		return cleanUp, true, err
	}
	d.Status, d.Error = "no_go", "abandoned: "+heard
	if err := q.AbandonDeploy(ctx, AbandonDeployParams{ID: d.ID, Now: sql.NullTime{Time: now, Valid: true}, Error: d.Error}); err != nil {
		return 0, false, err
	}
	cleanUp, err = SettleCopy(ctx, q, d, now)
	return cleanUp, false, err
}
