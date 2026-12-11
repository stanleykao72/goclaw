package cmd

// Fork-only helpers for the second (custom) migration line.
// Kept in their own file so upstream merges touch as little shared code as possible.

import (
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/nextlevelbuilder/goclaw/internal/upgrade"
)

// resolveCustomMigrationsDir: flag > GOCLAW_CUSTOM_MIGRATIONS_DIR > <exe dir>/migrations_custom.
func resolveCustomMigrationsDir() string {
	if customMigrationsDir != "" {
		return customMigrationsDir
	}
	if v := os.Getenv("GOCLAW_CUSTOM_MIGRATIONS_DIR"); v != "" {
		return v
	}
	exe, err := os.Executable()
	if err != nil {
		return "migrations_custom"
	}
	return filepath.Join(filepath.Dir(exe), "migrations_custom")
}

// selectedLine parses --line; the default is the upstream line.
func selectedLine() (upgrade.Line, error) { return upgrade.ParseLine(migrateLine) }

func lineDir(l upgrade.Line) string {
	if l == upgrade.LineCustom {
		return resolveCustomMigrationsDir()
	}
	return resolveMigrationsDir()
}

// newLineMigrator opens a migrator for the selected line.
func newLineMigrator(l upgrade.Line, dsn string) (*migrate.Migrate, error) {
	return upgrade.NewMigrate(l, dsn, lineDir(l))
}

// withLineDeps opens a read connection and builds Deps for both lines.
// Callers must call the returned close function.
func withLineDeps(dsn string) (upgrade.Deps, func(), error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return upgrade.Deps{}, nil, fmt.Errorf("connect: %w", err)
	}
	return upgrade.NewPGDeps(db, dsn, resolveMigrationsDir(), resolveCustomMigrationsDir()), func() { db.Close() }, nil
}

// guardMainUp refuses the incomplete-cutover state before an upstream-line `up`.
func guardMainUp(dsn string) error {
	d, closeDB, err := withLineDeps(dsn)
	if err != nil {
		return err
	}
	defer closeDB()
	return upgrade.GuardMainUp(d)
}

// printLineVersions prints the state and the loaded source of each line
// (read-only: no version table is created). With --line set, only that line.
func printLineVersions(w io.Writer, dsn string) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer db.Close()

	lines := []upgrade.Line{upgrade.LineMain, upgrade.LineCustom}
	if migrateLine != "" {
		l, err := selectedLine()
		if err != nil {
			return err
		}
		lines = []upgrade.Line{l}
	}
	for _, l := range lines {
		st, err := upgrade.ReadLineState(db, l)
		if err != nil {
			return fmt.Errorf("%s line: read version: %w", l, err)
		}
		if st.Recorded {
			fmt.Fprintf(w, "%s: version: %d, dirty: %v\n", l, st.Version, st.Dirty)
		} else {
			fmt.Fprintf(w, "%s: version: none (no version recorded), dirty: false\n", l)
		}
		src, err := upgrade.ScanSource(lineDir(l))
		if err != nil {
			fmt.Fprintf(w, "%s: source: %s (unreadable: %v)\n", l, src.Dir, err)
			continue
		}
		fmt.Fprintf(w, "%s: source: %s (highest %d)\n", l, src.Dir, src.Max)
	}
	return nil
}

// onboardRunMigrations is onboard step 4: the upstream line as before, then
// (fork-only) the custom line. Failures are reported, not fatal, like upstream.
func onboardRunMigrations(dsn string) {
	fmt.Print("  Running migrations... ")
	if err := guardMainUp(dsn); err != nil {
		fmt.Printf("REFUSED: %v\n", err)
		return
	}
	m, err := newMigrator(dsn)
	if err != nil {
		fmt.Printf("FAILED: %v\n", err)
		fmt.Println("  You can run it manually later: ./goclaw migrate up")
		return
	}
	if err := m.Up(); err != nil && err.Error() != "no change" {
		fmt.Printf("FAILED: %v\n", err)
		fmt.Println("  You can run it manually later: ./goclaw migrate up")
	} else {
		v, _, _ := m.Version()
		fmt.Printf("OK (version: %d)\n", v)
	}
	m.Close()

	cm, cErr := upgrade.NewPGMigrator(upgrade.LineCustom, dsn, resolveCustomMigrationsDir())
	if cErr != nil {
		fmt.Printf("  Custom migrations FAILED: %v\n", cErr)
		fmt.Println("  You can run it manually later: ./goclaw migrate --line custom up")
		return
	}
	defer cm.Close()
	if uErr := cm.Up(); uErr != nil {
		fmt.Printf("  Custom migrations FAILED: %v\n", uErr)
		fmt.Println("  You can run it manually later: ./goclaw migrate --line custom up")
	}
}
