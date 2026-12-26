package models

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/scttymn/gantry/auth"
	"github.com/scttymn/gantry/db"
	"golang.org/x/crypto/bcrypt"
)

const setupAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

var ErrSetUp = errors.New("setup is complete")

func IssueSetupCode(ctx context.Context, d *db.DB) (string, error) {
	code := make([]byte, 8)
	for i := range code {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(setupAlphabet))))
		if err != nil {
			return "", err
		}
		code[i] = setupAlphabet[n.Int64()]
	}
	digest, err := auth.Hash(string(code))
	if err != nil {
		return "", err
	}
	err = d.Tx(ctx, func(tx *db.Tx) error {
		q := New(tx)
		switch set, err := q.UserExists(ctx); {
		case err != nil:
			return err
		case set:
			return ErrSetUp
		}
		if err := q.ForgetSetupCodes(ctx); err != nil {
			return err
		}
		return q.AddSetupCode(ctx, digest)
	})
	if err != nil {
		return "", err
	}
	return string(code[:4]) + "-" + string(code[4:]), nil
}

func normalCode(typed string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return -1
	}, strings.ToUpper(typed))
}

func matchingSetupCode(ctx context.Context, q *Queries, typed string) (int64, error) {
	code := normalCode(typed)
	if len(code) != 8 {
		return 0, nil
	}
	codes, err := q.SetupCodes(ctx)
	if err != nil {
		return 0, err
	}
	for _, c := range codes {
		if bcrypt.CompareHashAndPassword([]byte(c.CodeDigest), []byte(code)) == nil {
			return c.ID, nil
		}
	}
	return 0, nil
}

var email = regexp.MustCompile(`^[a-zA-Z0-9.!#$%&'*+/=?^_` + "`" + `{|}~-]+@[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)

type Admin struct {
	Code, EmailAddress, Password, PasswordConfirmation string
}

type FieldErrors map[string][]string

func (e FieldErrors) Error() string {
	var parts []string
	for _, field := range slices.Sorted(maps.Keys(e)) {
		parts = append(parts, field+" "+strings.Join(e[field], ", "))
	}
	return strings.Join(parts, "; ")
}

func (a Admin) check() FieldErrors {
	errs := FieldErrors{}
	if a.EmailAddress == "" {
		errs["email_address"] = append(errs["email_address"], "can't be blank")
	}
	if !email.MatchString(a.EmailAddress) {
		errs["email_address"] = append(errs["email_address"], "doesn't look like an email address")
	}
	switch {
	case utf8.RuneCountInString(a.Password) < 12:
		errs["password"] = append(errs["password"], "needs at least 12 characters")
	case len(a.Password) > 72:
		errs["password"] = append(errs["password"], "needs at most 72 bytes")
	}
	if a.PasswordConfirmation != a.Password {
		errs["password_confirmation"] = append(errs["password_confirmation"], "doesn't match")
	}
	return errs
}

func (a Admin) Save(ctx context.Context, d *db.DB, now time.Time) (int64, error) {
	errs := a.check()
	id, err := matchingSetupCode(ctx, New(d.Read), a.Code)
	if err != nil {
		return 0, err
	}
	if id == 0 {
		errs["code"] = append(errs["code"], "doesn't match the one the installer printed")
	}
	if len(errs) > 0 {
		return 0, errs
	}
	digest, err := auth.Hash(a.Password)
	if err != nil {
		return 0, err
	}
	var user int64
	err = d.Tx(ctx, func(tx *db.Tx) error {
		q := New(tx)
		switch used, err := q.UseSetupCode(ctx, id); {
		case err != nil:
			return err
		case used != 1:
			return FieldErrors{"base": {"Setup was already completed. Sign in instead."}}
		}
		user, err = q.AddUser(ctx, AddUserParams{EmailAddress: auth.Normalize(a.EmailAddress), PasswordDigest: digest, CreatedAt: now, UpdatedAt: now})
		return err
	})
	return user, err
}
