package upgrade

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"testing"
)

// PostgreSQL-backed checks of the two migration lines. They need a PostgreSQL
// with pgvector and pgcrypto (migration 000001 creates both) and skip when
// TEST_DATABASE_URL is unset, like the other PG tests in this repo. Each test
// creates and drops its own database, so the target instance is not otherwise touched.
// The URL must be postgres:// form with a role that may CREATE DATABASE.

const (
	mainDirForTest   = "../../migrations"
	customDirForTest = "../../migrations_custom"
)

func scratchDB(t *testing.T) (dsn string, db *sql.DB) {
	t.Helper()
	admin := os.Getenv("TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping PostgreSQL line tests")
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
	name := "goclaw_lines_" + hex.EncodeToString(b)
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

func pgDeps(db *sql.DB, dsn string) Deps { return NewPGDeps(db, dsn, mainDirForTest, customDirForTest) }

func mustState(t *testing.T, db *sql.DB, l Line) LineState {
	t.Helper()
	s, err := ReadLineState(db, l)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// contentHash is a row-level hash of the three custom-owned data sets.
func contentHash(t *testing.T, db *sql.DB) string {
	t.Helper()
	var h string
	err := db.QueryRow(`SELECT md5(
	  COALESCE((SELECT string_agg(n::text, '|' ORDER BY n::text) FROM nlm_notebooks n), '') ||
	  COALESCE((SELECT string_agg(c::text, '|' ORDER BY c::text) FROM nlm_ingest_cursor c), '') ||
	  COALESCE((SELECT string_agg(a.id::text || a.other_config::text, '|' ORDER BY a.id::text) FROM agents a), ''))`).Scan(&h)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestPG_FreshDatabase(t *testing.T) {
	dsn, db := scratchDB(t)
	if err := UpLines(pgDeps(db, dsn)); err != nil {
		t.Fatal(err)
	}
	m, c := mustState(t, db, LineMain), mustState(t, db, LineCustom)
	if !m.Recorded || m.Version != RequiredSchemaVersion || m.Dirty {
		t.Errorf("main = %+v", m)
	}
	if !c.Recorded || c.Version != CustomRequiredSchemaVersion || c.Dirty {
		t.Errorf("custom = %+v", c)
	}
	if ok, _ := CustomObjectsExist(db); !ok {
		t.Error("custom objects must exist")
	}
}

// Existing database: upstream line at its required version, custom objects
// present with data, custom version table absent (the pre-split shape after
// the operator forced the upstream line back to 80).
func TestPG_ExistingDatabaseBootstrapsCustomLine(t *testing.T) {
	dsn, db := scratchDB(t)
	d := pgDeps(db, dsn)
	if err := UpLines(d); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO nlm_notebooks (tenant_id, scope_kind, scope_id, notebook_id, drive_doc_id)
		SELECT id, 'shared', '', 'nb-1', 'doc-1' FROM tenants LIMIT 1`); err != nil {
		t.Fatalf("seed nlm_notebooks: %v", err)
	}
	if _, err := db.Exec("DROP TABLE " + CustomMigrationsTable); err != nil {
		t.Fatal(err)
	}
	before := contentHash(t, db)

	if err := UpLines(d); err != nil {
		t.Fatalf("upgrade on existing database: %v", err)
	}
	if c := mustState(t, db, LineCustom); !c.Recorded || c.Version != 3 || c.Dirty {
		t.Fatalf("custom = %+v, want version 3 not dirty", c)
	}
	if after := contentHash(t, db); after != before {
		t.Fatalf("custom data changed by bootstrap: %s -> %s", before, after)
	}
}

func TestPG_IncompleteCutoverRefusedAndNothingChanges(t *testing.T) {
	dsn, db := scratchDB(t)
	d := pgDeps(db, dsn)
	if err := UpLines(d); err != nil {
		t.Fatal(err)
	}
	// Recreate the pre-split shape: upstream line says 83, custom table absent.
	if _, err := db.Exec("DROP TABLE " + CustomMigrationsTable); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE schema_migrations SET version = 83"); err != nil {
		t.Fatal(err)
	}
	snap := func() string {
		var s string
		if err := db.QueryRow(`SELECT (SELECT version::text FROM schema_migrations) || '/' ||
			(SELECT count(*)::text FROM pg_tables WHERE schemaname = current_schema())`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := snap()
	if err := UpLines(d); !errors.Is(err, ErrRefused) {
		t.Fatalf("UpLines err = %v, want ErrRefused", err)
	}
	if err := GuardMainUp(d); !errors.Is(err, ErrRefused) {
		t.Fatalf("GuardMainUp err = %v, want ErrRefused", err)
	}
	if _, err := StartupCheck(d, true); err == nil {
		t.Fatal("startup with auto-upgrade must be refused")
	}
	if after := snap(); after != before {
		t.Fatalf("refusal must not change the database: %s -> %s", before, after)
	}
	if ok, _ := CustomObjectsExist(db); !ok {
		t.Fatal("custom objects must be untouched")
	}
	// After force 80 on the upstream line the guard no longer refuses. This
	// scratch database already holds the upstream 081+ objects, so the
	// verdict is checked instead of re-running those migrations on it.
	if err := ForceLine(d, LineMain, 80); err != nil {
		t.Fatal(err)
	}
	if err := GuardMainUp(d); err != nil {
		t.Fatalf("guard still refuses after force 80: %v", err)
	}
	_, v, err := d.Check()
	if err != nil || v.Refuse || !v.MigrateMain {
		t.Fatalf("after force 80 want a non-refusing verdict that migrates main: %+v err=%v", v, err)
	}
}

func TestPG_ForceTouchesOnlySelectedLine(t *testing.T) {
	dsn, db := scratchDB(t)
	d := pgDeps(db, dsn)
	if err := UpLines(d); err != nil {
		t.Fatal(err)
	}
	if err := ForceLine(d, LineMain, 80); err != nil {
		t.Fatal(err)
	}
	if c := mustState(t, db, LineCustom); c.Version != 3 || c.Dirty {
		t.Fatalf("forcing main changed custom: %+v", c)
	}
	if m := mustState(t, db, LineMain); m.Version != 80 {
		t.Fatalf("main = %+v", m)
	}
	if err := ForceLine(d, LineCustom, 2); err != nil {
		t.Fatal(err)
	}
	if m := mustState(t, db, LineMain); m.Version != 80 {
		t.Fatalf("forcing custom changed main: %+v", m)
	}
}

func TestPG_BehindDirtyAhead(t *testing.T) {
	dsn, db := scratchDB(t)
	d := pgDeps(db, dsn)
	if err := UpLines(d); err != nil {
		t.Fatal(err)
	}
	// behind (custom)
	if _, err := db.Exec("UPDATE " + CustomMigrationsTable + " SET version = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := StartupCheck(d, false); err == nil {
		t.Fatal("custom behind without auto-upgrade must refuse")
	}
	// dirty (custom)
	if _, err := db.Exec("UPDATE " + CustomMigrationsTable + " SET dirty = true"); err != nil {
		t.Fatal(err)
	}
	if err := UpLines(d); !errors.Is(err, ErrRefused) {
		t.Fatalf("dirty custom: err = %v", err)
	}
	// ahead (custom)
	if _, err := db.Exec("UPDATE " + CustomMigrationsTable + " SET version = 9, dirty = false"); err != nil {
		t.Fatal(err)
	}
	if err := UpLines(d); !errors.Is(err, ErrRefused) {
		t.Fatalf("ahead custom: err = %v", err)
	}
}
