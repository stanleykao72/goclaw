package upgrade

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

// Line identifies one of the two independent migration lines.
type Line string

const (
	// LineMain is the upstream line (migrations/, table schema_migrations).
	LineMain Line = "main"
	// LineCustom is the fork-only line (migrations_custom/, table schema_migrations_custom).
	LineCustom Line = "custom"
)

// ParseLine maps a CLI value to a Line. Empty selects the upstream line.
func ParseLine(s string) (Line, error) {
	switch s {
	case "", "main", "upstream":
		return LineMain, nil
	case "custom":
		return LineCustom, nil
	}
	return "", fmt.Errorf("unknown migration line %q (use main or custom)", s)
}

func (l Line) label() string {
	if l == LineCustom {
		return "custom"
	}
	return "upstream (main)"
}

// LineState is what one version table says.
type LineState struct {
	// Recorded is false when the version table is absent or holds no row.
	Recorded bool
	Version  uint
	Dirty    bool
}

// LinesInput is everything Evaluate needs; it performs no I/O.
type LinesInput struct {
	Main, Custom   LineState
	CustomObjects  bool // custom objects (nlm_notebooks) already exist in the database
	MainRequired   uint
	CustomRequired uint
}

// RefuseReason says why a start or migration is refused.
type RefuseReason int

const (
	ReasonNone RefuseReason = iota
	ReasonDirty
	ReasonIncompleteCutover
	ReasonAhead
)

// Verdict is the pure decision for a LinesInput.
type Verdict struct {
	Refuse        bool
	Reason        RefuseReason
	Line          Line
	Message       string
	MigrateMain   bool
	MigrateCustom bool
}

// Compatible reports a verdict with nothing to do and nothing wrong.
func (v Verdict) Compatible() bool { return !v.Refuse && !v.MigrateMain && !v.MigrateCustom }

// Evaluate decides what to do. Order: dirty, incomplete cutover, ahead, behind.
// Incomplete cutover is checked before "ahead" so a pre-split database (main
// at 83) gets the precise cutover message instead of "binary too old".
func Evaluate(in LinesInput) Verdict {
	if in.Main.Dirty {
		return refuse(ReasonDirty, LineMain, dirtyMsg(LineMain, in.Main.Version))
	}
	if in.Custom.Dirty {
		return refuse(ReasonDirty, LineCustom, dirtyMsg(LineCustom, in.Custom.Version))
	}
	if !in.Custom.Recorded && in.CustomObjects && in.Main.Recorded && in.Main.Version == legacyCustomMainVersion {
		return refuse(ReasonIncompleteCutover, LineMain, incompleteCutoverMsg())
	}
	if in.Main.Version > in.MainRequired {
		return refuse(ReasonAhead, LineMain, aheadMsg(LineMain, in.Main.Version, in.MainRequired))
	}
	if in.Custom.Version > in.CustomRequired {
		return refuse(ReasonAhead, LineCustom, aheadMsg(LineCustom, in.Custom.Version, in.CustomRequired))
	}
	return Verdict{
		MigrateMain:   !in.Main.Recorded || in.Main.Version < in.MainRequired,
		MigrateCustom: !in.Custom.Recorded || in.Custom.Version < in.CustomRequired,
	}
}

func refuse(r RefuseReason, l Line, msg string) Verdict {
	return Verdict{Refuse: true, Reason: r, Line: l, Message: msg}
}

func dirtyMsg(l Line, v uint) string {
	flag := ""
	if l == LineCustom {
		flag = " --line custom"
	}
	return fmt.Sprintf(
		"The %s migration line is in a dirty state (version %d).\n"+
			"This usually means a migration failed partway.\n\n"+
			"  Fix:  ./goclaw migrate%s force %d\n"+
			"  Then: ./goclaw upgrade\n",
		l.label(), v, flag, int(v)-1)
}

func aheadMsg(l Line, cur, req uint) string {
	return fmt.Sprintf(
		"The %s migration line (v%d) is newer than this binary (requires v%d).\n"+
			"You may be running an older version of goclaw.\n\n"+
			"  Fix: upgrade your goclaw binary to the latest version.\n",
		l.label(), cur, req)
}

func incompleteCutoverMsg() string {
	return "This database has the custom objects (nlm_*) but no custom migration version table, " +
		"and the upstream line is at version 83: the two-line cutover is incomplete.\n" +
		"No migration was run.\n\n" +
		"  Complete the cutover procedure first: ./goclaw migrate force 80   (upstream line only; changes the version number, runs no SQL)\n" +
		"  Then:                                  ./goclaw upgrade\n"
}

// FormatBehind is the message for a behind line when auto-upgrade is off.
func FormatBehind(v Verdict, in LinesInput) string {
	msg := ""
	if v.MigrateMain {
		msg += fmt.Sprintf("The upstream (main) migration line is outdated: current v%d, required v%d.\n", in.Main.Version, in.MainRequired)
	}
	if v.MigrateCustom {
		msg += fmt.Sprintf("The custom migration line is outdated: current v%d, required v%d.\n", in.Custom.Version, in.CustomRequired)
	}
	return msg + "\n  Run:  ./goclaw upgrade\n" +
		"  Or:   ./goclaw migrate up   (upstream line)  and  ./goclaw migrate --line custom up\n\n" +
		"  Docker/CI: set GOCLAW_AUTO_UPGRADE=true to upgrade automatically on startup.\n"
}

// ErrRefused marks a refusal produced by Evaluate; the wrapped text is the operator message.
var ErrRefused = errors.New("migration refused")

// Migrator is the subset of *migrate.Migrate the orchestration needs.
// Up must return nil (not migrate.ErrNoChange) when nothing is pending.
type Migrator interface {
	Up() error
	Force(version int) error
	Close()
}

// Deps injects database access so the orchestration is testable without PostgreSQL.
type Deps struct {
	MainRequired   uint
	CustomRequired uint
	ReadState      func(Line) (LineState, error)
	CustomObjects  func() (bool, error)
	NewMigrator    func(Line) (Migrator, error)
}

// Input reads both version tables and the custom-object probe (read-only).
func (d Deps) Input() (LinesInput, error) {
	var in LinesInput
	var err error
	if in.Main, err = d.ReadState(LineMain); err != nil {
		return in, fmt.Errorf("read upstream version: %w", err)
	}
	if in.Custom, err = d.ReadState(LineCustom); err != nil {
		return in, fmt.Errorf("read custom version: %w", err)
	}
	if in.CustomObjects, err = d.CustomObjects(); err != nil {
		return in, fmt.Errorf("probe custom objects: %w", err)
	}
	in.MainRequired, in.CustomRequired = d.MainRequired, d.CustomRequired
	return in, nil
}

// Check reads state and evaluates it.
func (d Deps) Check() (LinesInput, Verdict, error) {
	in, err := d.Input()
	if err != nil {
		return in, Verdict{}, err
	}
	return in, Evaluate(in), nil
}

func refusedErr(v Verdict) error { return fmt.Errorf("%w:\n%s", ErrRefused, v.Message) }

// GuardMainUp refuses only the incomplete-cutover state. It is the guard for
// `migrate up` on the upstream line; it opens no migrator and writes nothing.
func GuardMainUp(d Deps) error {
	_, v, err := d.Check()
	if err != nil {
		return err
	}
	if v.Refuse && v.Reason == ReasonIncompleteCutover {
		return refusedErr(v)
	}
	return nil
}

// StartupCheck is the gateway startup gate for both lines. It returns
// migrated=true when it applied migrations (the caller then runs data hooks).
// Refusals: dirty/ahead/incomplete cutover (always), behind without auto-upgrade
// (message names the line and the command). With auto=true it applies the
// upstream line, then the custom line, and re-reads both to confirm.
func StartupCheck(d Deps, auto bool) (migrated bool, err error) {
	in, v, err := d.Check()
	if err != nil {
		return false, err
	}
	if v.Refuse {
		return false, errors.New(v.Message)
	}
	if v.Compatible() {
		return false, nil
	}
	if !auto {
		return false, errors.New(FormatBehind(v, in))
	}
	if err := UpLines(d); err != nil {
		return false, err
	}
	after, v2, err := d.Check()
	if err != nil {
		return true, err
	}
	if v2.Refuse || !v2.Compatible() {
		return true, fmt.Errorf("auto-upgrade finished but versions are not at the required levels (upstream v%d/%d, custom v%d/%d)",
			after.Main.Version, after.MainRequired, after.Custom.Version, after.CustomRequired)
	}
	return true, nil
}

// UpLines applies the upstream line, then the custom line. Any refusal
// (dirty, ahead, incomplete cutover) returns ErrRefused before any migration runs.
func UpLines(d Deps) error {
	_, v, err := d.Check()
	if err != nil {
		return err
	}
	if v.Refuse {
		return refusedErr(v)
	}
	if v.MigrateMain {
		if err := upOne(d, LineMain); err != nil {
			return err
		}
	}
	if v.MigrateCustom {
		if err := upOne(d, LineCustom); err != nil {
			return err
		}
	}
	return nil
}

func upOne(d Deps, l Line) error {
	m, err := d.NewMigrator(l)
	if err != nil {
		return fmt.Errorf("%s line: create migrator: %w", l, err)
	}
	defer m.Close()
	// Migrator.Up returns nil when there is nothing to apply.
	if err := m.Up(); err != nil {
		return fmt.Errorf("%s line: migrate up: %w", l, err)
	}
	return nil
}

// ForceLine forces the version of exactly one line.
func ForceLine(d Deps, l Line, version int) error {
	m, err := d.NewMigrator(l)
	if err != nil {
		return fmt.Errorf("%s line: create migrator: %w", l, err)
	}
	defer m.Close()
	if err := m.Force(version); err != nil {
		return fmt.Errorf("%s line: force version: %w", l, err)
	}
	return nil
}

// ─── Source scanning (shown by `migrate version`) ────────────────────────────

// SourceInfo describes a migration directory actually used.
type SourceInfo struct {
	Dir string // absolute path
	Max uint   // highest version among *.up.sql files
}

var upFileRe = regexp.MustCompile(`^(\d+)_.*\.up\.sql$`)

// ScanSource resolves dir to an absolute path and finds the highest up-migration number.
func ScanSource(dir string) (SourceInfo, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return SourceInfo{}, err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return SourceInfo{Dir: abs}, err
	}
	info := SourceInfo{Dir: abs}
	for _, e := range entries {
		m := upFileRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, err := strconv.ParseUint(m[1], 10, 64)
		if err == nil && uint(n) > info.Max {
			info.Max = uint(n)
		}
	}
	return info, nil
}
