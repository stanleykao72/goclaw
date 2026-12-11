package upgrade

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// tableFor maps a line to its version table.
func tableFor(l Line) string {
	if l == LineCustom {
		return CustomMigrationsTable
	}
	return MainMigrationsTable
}

// ReadLineState reads one version table without writing anything.
// An absent table or an empty table both mean "not recorded".
func ReadLineState(db *sql.DB, l Line) (LineState, error) {
	table := tableFor(l)
	var reg sql.NullString
	if err := db.QueryRow("SELECT to_regclass($1)::text", table).Scan(&reg); err != nil {
		return LineState{}, err
	}
	if !reg.Valid {
		return LineState{}, nil
	}
	var version int64
	var dirty bool
	// table comes from a constant above, never from input.
	err := db.QueryRow("SELECT version, dirty FROM "+table+" LIMIT 1").Scan(&version, &dirty)
	if errors.Is(err, sql.ErrNoRows) {
		return LineState{}, nil
	}
	if err != nil {
		return LineState{}, err
	}
	if version < 0 {
		version = 0
	}
	return LineState{Recorded: true, Version: uint(version), Dirty: dirty}, nil
}

// CustomObjectsExist reports whether the custom objects already exist (catalog read only).
func CustomObjectsExist(db *sql.DB) (bool, error) {
	var ok bool
	err := db.QueryRow("SELECT to_regclass($1) IS NOT NULL", customProbeTable).Scan(&ok)
	return ok, err
}

// SourceURL formats an absolute directory as a golang-migrate file source URL.
func SourceURL(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	abs = strings.ReplaceAll(filepath.ToSlash(abs), `\`, `/`)
	if len(abs) >= 2 && abs[1] == ':' {
		abs = "/" + abs
	}
	return "file://" + abs
}

type pgMigrator struct{ m *migrate.Migrate }

func (p pgMigrator) Up() error {
	if err := p.m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}
func (p pgMigrator) Force(v int) error { return p.m.Force(v) }
func (p pgMigrator) Close()            { _, _ = p.m.Close() }

// NewMigrate opens a *migrate.Migrate for one line. The main line is opened
// exactly as upstream does (migrate.New, default table). The custom line uses
// its own version table through postgres.WithInstance (not a DSN parameter, so
// any DSN form works). The caller owns Close.
func NewMigrate(l Line, dsn, dir string) (*migrate.Migrate, error) {
	if l != LineCustom {
		m, err := migrate.New(SourceURL(dir), dsn)
		if err != nil {
			return nil, fmt.Errorf("create migrator: %w", err)
		}
		return m, nil
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	drv, err := postgres.WithInstance(db, &postgres.Config{MigrationsTable: CustomMigrationsTable})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("postgres driver: %w", err)
	}
	m, err := migrate.NewWithDatabaseInstance(SourceURL(dir), "postgres", drv)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("create migrator: %w", err)
	}
	return m, nil
}

// NewPGMigrator is NewMigrate wrapped as a Migrator for the orchestration.
func NewPGMigrator(l Line, dsn, dir string) (Migrator, error) {
	m, err := NewMigrate(l, dsn, dir)
	if err != nil {
		return nil, err
	}
	return pgMigrator{m: m}, nil
}

// NewPGDeps builds Deps backed by a real database. db is used for read-only
// state reads; each migrator opens its own connection.
func NewPGDeps(db *sql.DB, dsn, mainDir, customDir string) Deps {
	return Deps{
		MainRequired:   RequiredSchemaVersion,
		CustomRequired: CustomRequiredSchemaVersion,
		ReadState:      func(l Line) (LineState, error) { return ReadLineState(db, l) },
		CustomObjects:  func() (bool, error) { return CustomObjectsExist(db) },
		NewMigrator: func(l Line) (Migrator, error) {
			if l == LineCustom {
				return NewPGMigrator(l, dsn, customDir)
			}
			return NewPGMigrator(l, dsn, mainDir)
		},
	}
}

// UpFromDirs applies the upstream line then the custom line from the given
// directories. It is the entry point for shared test helpers, so test
// databases carry both lines exactly like a real upgrade.
func UpFromDirs(dsn, mainDir, customDir string) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	return UpLines(NewPGDeps(db, dsn, mainDir, customDir))
}
