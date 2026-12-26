package test

import (
	"testing"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/testkit"

	"github.com/scttymn/houston/mission_control/db/migrations"
)

func DB(t testing.TB) *db.DB { return testkit.DB(t, migrations.Up) }
