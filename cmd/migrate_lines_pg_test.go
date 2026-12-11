package cmd

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/nextlevelbuilder/goclaw/internal/upgrade"
)

// PostgreSQL-backed checks of the command wiring. They skip when
// TEST_DATABASE_URL is unset; each test creates and drops its own database.

func cmdScratchDB(t *testing.T) (dsn string, db *sql.DB) {
	t.Helper()
	admin := os.Getenv("TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping PostgreSQL command tests")
	}
	u, err := url.Parse(admin)
	if err != nil || u.Scheme == "" {
		t.Skipf("TEST_DATABASE_URL is not URL form: %v", err)
	}
	adminDB, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := adminDB.Ping(); err != nil {
		adminDB.Close()
		t.Skipf("PostgreSQL not reachable: %v", err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "goclaw_cmd_" + hex.EncodeToString(b)
	if _, err := adminDB.Exec("CREATE DATABASE " + name); err != nil {
		adminDB.Close()
		t.Fatalf("create scratch database: %v", err)
	}
	u.Path = "/" + name
	dsn = u.String()
	db, err = sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
		adminDB.Close()
	})
	return dsn, db
}

// useDirs points the package-level flag variables and DSN env at the test
// database and the repo's migration directories, restoring them afterwards.
func useDirs(t *testing.T, dsn string) {
	t.Helper()
	oldM, oldC, oldL := migrationsDir, customMigrationsDir, migrateLine
	migrationsDir, customMigrationsDir, migrateLine = "../migrations", "../migrations_custom", ""
	t.Cleanup(func() { migrationsDir, customMigrationsDir, migrateLine = oldM, oldC, oldL })
	cfg := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfg, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCLAW_CONFIG", cfg)
	t.Setenv("GOCLAW_POSTGRES_DSN", dsn)
}

func runMigrate(t *testing.T, args ...string) error {
	t.Helper()
	c := migrateCmd()
	c.SilenceUsage, c.SilenceErrors = true, true
	// migrateCmd() re-registers its flags, which resets the package variables,
	// so the directories go in as real flags.
	c.SetArgs(append([]string{"--migrations-dir", "../migrations", "--custom-migrations-dir", "../migrations_custom"}, args...))
	return c.Execute()
}

func lineState(t *testing.T, db *sql.DB, l upgrade.Line) upgrade.LineState {
	t.Helper()
	s, err := upgrade.ReadLineState(db, l)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPGCmd_MigrateUpRefusesIncompleteCutover(t *testing.T) {
	dsn, db := cmdScratchDB(t)
	useDirs(t, dsn)
	if err := upgrade.UpFromDirs(dsn, "../migrations", "../migrations_custom"); err != nil {
		t.Fatal(err)
	}
	// Pre-split shape: upstream line says 83, custom version table absent.
	if _, err := db.Exec("DROP TABLE " + upgrade.CustomMigrationsTable); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE schema_migrations SET version = 83"); err != nil {
		t.Fatal(err)
	}

	err := runMigrate(t, "up")
	if err == nil || !strings.Contains(err.Error(), "cutover") {
		t.Fatalf("migrate up must refuse with the cutover message, got %v", err)
	}
	if s := lineState(t, db, upgrade.LineMain); s.Version != 83 || s.Dirty {
		t.Fatalf("refusal must not touch the version table: %+v", s)
	}

	// After force 80 (upstream line only) the guard no longer refuses. This
	// scratch database already holds the upstream objects, so the guard is
	// checked directly instead of re-running migrations 081+ on it.
	if err := runMigrate(t, "force", "80"); err != nil {
		t.Fatal(err)
	}
	if err := guardMainUp(dsn); err != nil {
		t.Fatalf("guard still refuses after force 80: %v", err)
	}
	if s := lineState(t, db, upgrade.LineCustom); s.Recorded {
		t.Fatalf("upstream-line up must not touch the custom line: %+v", s)
	}
}

func TestPGCmd_LineFlagSelectsCustomLine(t *testing.T) {
	dsn, db := cmdScratchDB(t)
	useDirs(t, dsn)
	if err := runMigrate(t, "up"); err != nil {
		t.Fatal(err)
	}
	if s := lineState(t, db, upgrade.LineCustom); s.Recorded {
		t.Fatalf("custom line must stay untouched by default: %+v", s)
	}
	if err := runMigrate(t, "--line", "custom", "up"); err != nil {
		t.Fatal(err)
	}
	if s := lineState(t, db, upgrade.LineCustom); s.Version != 3 || s.Dirty {
		t.Fatalf("custom = %+v", s)
	}
	mainBefore := lineState(t, db, upgrade.LineMain)
	if err := runMigrate(t, "--line", "custom", "force", "2"); err != nil {
		t.Fatal(err)
	}
	if got := lineState(t, db, upgrade.LineMain); got != mainBefore {
		t.Fatalf("force on custom changed main: %+v -> %+v", mainBefore, got)
	}
	if s := lineState(t, db, upgrade.LineCustom); s.Version != 2 {
		t.Fatalf("custom = %+v", s)
	}
	if err := runMigrate(t, "--line", "custom", "drop"); err == nil {
		t.Fatal("drop must be refused for the custom line")
	}
}

func TestPGCmd_PrintLineVersionsShowsBothLinesAndSources(t *testing.T) {
	dsn, _ := cmdScratchDB(t)
	useDirs(t, dsn)
	if err := upgrade.UpFromDirs(dsn, "../migrations", "../migrations_custom"); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := printLineVersions(&buf, dsn); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		fmt.Sprintf("main: version: %d, dirty: false", upgrade.RequiredSchemaVersion),
		"custom: version: 3, dirty: false",
		"main: source: ", fmt.Sprintf("(highest %d)", upgrade.RequiredSchemaVersion),
		"custom: source: ", "(highest 3)",
		"migrations_custom",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// With --line only that line is shown, and nothing is written (no table created).
	migrateLine = "custom"
	buf.Reset()
	if err := printLineVersions(&buf, dsn); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "main:") || !strings.Contains(buf.String(), "custom: version: 3") {
		t.Errorf("--line custom output wrong:\n%s", buf.String())
	}
}

func TestPGCmd_VersionIsReadOnlyOnFreshDatabase(t *testing.T) {
	dsn, db := cmdScratchDB(t)
	useDirs(t, dsn)
	var buf bytes.Buffer
	if err := printLineVersions(&buf, dsn); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "main: version: none") || !strings.Contains(buf.String(), "custom: version: none") {
		t.Errorf("fresh database output:\n%s", buf.String())
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pg_tables WHERE schemaname = current_schema()`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("version must not create tables, found %d", n)
	}
}

func TestPGCmd_OnboardRunsBothLines(t *testing.T) {
	dsn, db := cmdScratchDB(t)
	useDirs(t, dsn)
	onboardRunMigrations(dsn)
	if s := lineState(t, db, upgrade.LineMain); s.Version != upgrade.RequiredSchemaVersion || s.Dirty {
		t.Fatalf("main = %+v", s)
	}
	if s := lineState(t, db, upgrade.LineCustom); s.Version != upgrade.CustomRequiredSchemaVersion || s.Dirty {
		t.Fatalf("custom = %+v", s)
	}
}
