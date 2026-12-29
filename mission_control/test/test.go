package test

import (
	"context"
	"testing"

	"github.com/scttymn/gantry/auth"
	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/testkit"

	"github.com/scttymn/houston/mission_control/db/migrations"
)

func DB(t testing.TB) *db.DB { return testkit.DB(t, migrations.Up) }

func SignInUser(t testing.TB, d *db.DB, email, passwordDigest string) {
	t.Helper()
	ctx := context.Background()
	err := d.Tx(ctx, func(tx *db.Tx) error {
		var id int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO users DEFAULT VALUES RETURNING id`).Scan(&id); err != nil {
			return err
		}
		return (&auth.Auth{DB: d}).AddEmail(ctx, tx, id, email, passwordDigest)
	})
	if err != nil {
		t.Fatal(err)
	}
}
