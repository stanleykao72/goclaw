package cmd

import (
	"database/sql"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/upgrade"
)

// Fix round item 6: the incomplete-cutover guard must cover every path that can
// run the custom line, not only `migrate up` on the upstream line. Otherwise
// `migrate --line custom up` (or onboard) records the custom line first and the
// upstream migrations 081-083 are skipped for good.

// preSplitDB builds the pre-split shape: custom objects present, no custom
// version table, upstream line recorded at 83.
func preSplitDB(t *testing.T, db *sql.DB, dsn string) {
	t.Helper()
	if err := upgrade.UpFromDirs(dsn, "../migrations", "../migrations_custom"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP TABLE " + upgrade.CustomMigrationsTable); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE schema_migrations SET version = 83"); err != nil {
		t.Fatal(err)
	}
}

func assertCutoverUntouched(t *testing.T, db *sql.DB) {
	t.Helper()
	if s := lineState(t, db, upgrade.LineCustom); s.Recorded {
		t.Fatalf("custom line must not be recorded while the cutover is incomplete: %+v", s)
	}
	if s := lineState(t, db, upgrade.LineMain); s.Version != 83 || s.Dirty {
		t.Fatalf("upstream line must stay at 83: %+v", s)
	}
}

func TestPGCmd_CustomLineUpRefusesIncompleteCutover(t *testing.T) {
	dsn, db := cmdScratchDB(t)
	useDirs(t, dsn)
	preSplitDB(t, db, dsn)

	err := runMigrate(t, "--line", "custom", "up")
	if err == nil {
		t.Fatal("migrate --line custom up must refuse while the cutover is incomplete")
	}
	assertCutoverUntouched(t, db)
}

func TestPGCmd_OnboardRefusesIncompleteCutover(t *testing.T) {
	dsn, db := cmdScratchDB(t)
	useDirs(t, dsn)
	preSplitDB(t, db, dsn)

	onboardRunMigrations(dsn)
	assertCutoverUntouched(t, db)
}

// Review round L1: `migrate goto` is a forward-migration path too; it needs the
// same guard on both lines. (`force` stays unguarded: it is the runbook's
// recovery step.)
func TestPGCmd_GotoRefusesIncompleteCutover(t *testing.T) {
	for _, args := range [][]string{
		{"goto", "90"},
		{"--line", "custom", "goto", "3"},
	} {
		t.Run(args[len(args)-2], func(t *testing.T) {
			dsn, db := cmdScratchDB(t)
			useDirs(t, dsn)
			preSplitDB(t, db, dsn)

			if err := runMigrate(t, args...); err == nil {
				t.Fatalf("migrate %v must refuse while the cutover is incomplete", args)
			}
			assertCutoverUntouched(t, db)
		})
	}
}
