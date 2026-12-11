package upgrade

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4/source"
	_ "github.com/golang-migrate/migrate/v4/source/file"
)

// ─── Evaluate: the six starting points (gateway-schema-lines) ────────────────

func rec(v uint) LineState   { return LineState{Recorded: true, Version: v} }
func dirty(v uint) LineState { return LineState{Recorded: true, Version: v, Dirty: true} }
func none() LineState        { return LineState{} }
func in(m, c LineState, objs bool) LinesInput {
	return LinesInput{Main: m, Custom: c, CustomObjects: objs, MainRequired: 99, CustomRequired: 3}
}

func TestEvaluate(t *testing.T) {
	cases := []struct {
		name          string
		in            LinesInput
		refuse        bool
		reason        RefuseReason
		line          Line
		migrateMain   bool
		migrateCustom bool
		msgContains   []string
	}{
		{name: "fresh: nothing recorded, no custom objects", in: in(none(), none(), false),
			migrateMain: true, migrateCustom: true},
		{name: "existing: main 80 + custom objects, no custom table", in: in(rec(80), none(), true),
			migrateMain: true, migrateCustom: true},
		{name: "incomplete cutover: main 83 + custom objects + no custom table", in: in(rec(83), none(), true),
			refuse: true, reason: ReasonIncompleteCutover, line: LineMain,
			msgContains: []string{"cutover", "migrate force 80"}},
		{name: "behind: custom line behind only", in: in(rec(99), rec(1), true),
			migrateCustom: true},
		{name: "behind: main behind only", in: in(rec(90), rec(3), true),
			migrateMain: true},
		{name: "dirty custom", in: in(rec(99), dirty(2), true),
			refuse: true, reason: ReasonDirty, line: LineCustom, msgContains: []string{"custom"}},
		{name: "dirty main", in: in(dirty(95), rec(3), true),
			refuse: true, reason: ReasonDirty, line: LineMain, msgContains: []string{"upstream", "main"}},
		{name: "dirty main wins over custom state", in: in(dirty(95), none(), false),
			refuse: true, reason: ReasonDirty, line: LineMain},
		{name: "ahead custom", in: in(rec(99), rec(4), true),
			refuse: true, reason: ReasonAhead, line: LineCustom, msgContains: []string{"custom"}},
		{name: "ahead main", in: in(rec(100), rec(3), true),
			refuse: true, reason: ReasonAhead, line: LineMain},
		{name: "compatible", in: in(rec(99), rec(3), true)},
		{name: "main 83 with a recorded custom table is not an incomplete cutover", in: in(rec(83), rec(3), true),
			migrateMain: true},
		{name: "main 83 without custom objects is not an incomplete cutover", in: in(rec(83), none(), false),
			migrateMain: true, migrateCustom: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := Evaluate(c.in)
			if v.Refuse != c.refuse {
				t.Fatalf("Refuse=%v want %v (msg=%q)", v.Refuse, c.refuse, v.Message)
			}
			if c.refuse {
				if v.Reason != c.reason || v.Line != c.line {
					t.Fatalf("reason/line=%v/%v want %v/%v", v.Reason, v.Line, c.reason, c.line)
				}
				if v.MigrateMain || v.MigrateCustom {
					t.Fatalf("refused verdict must not migrate anything: %+v", v)
				}
				for _, s := range c.msgContains {
					if !strings.Contains(v.Message, s) {
						t.Errorf("message %q lacks %q", v.Message, s)
					}
				}
				return
			}
			if v.MigrateMain != c.migrateMain || v.MigrateCustom != c.migrateCustom {
				t.Fatalf("migrate main/custom=%v/%v want %v/%v", v.MigrateMain, v.MigrateCustom, c.migrateMain, c.migrateCustom)
			}
		})
	}
}

func TestEvaluate_BehindMessageNamesLineAndCommand(t *testing.T) {
	v := Evaluate(in(rec(99), rec(1), true))
	msg := FormatBehind(v, in(rec(99), rec(1), true))
	if !strings.Contains(msg, "custom") || !strings.Contains(msg, "goclaw upgrade") {
		t.Fatalf("behind message must name the custom line and the command: %q", msg)
	}
}

// ─── Orchestration with a fake driver ────────────────────────────────────────

type fakeMig struct {
	line  Line
	log   *[]string
	upErr error
}

func (f *fakeMig) Up() error {
	*f.log = append(*f.log, "up:"+string(f.line))
	return f.upErr
}
func (f *fakeMig) Force(v int) error {
	*f.log = append(*f.log, "force:"+string(f.line))
	return nil
}
func (f *fakeMig) Close() {}

func fakeDeps(log *[]string, m, c LineState, objs bool, upErr error) Deps {
	return Deps{
		MainRequired:   99,
		CustomRequired: 3,
		ReadState: func(l Line) (LineState, error) {
			if l == LineMain {
				return m, nil
			}
			return c, nil
		},
		CustomObjects: func() (bool, error) { return objs, nil },
		NewMigrator: func(l Line) (Migrator, error) {
			*log = append(*log, "open:"+string(l))
			return &fakeMig{line: l, log: log, upErr: upErr}, nil
		},
	}
}

func TestUpLines_OrderMainThenCustom(t *testing.T) {
	var log []string
	if err := UpLines(fakeDeps(&log, none(), none(), false, nil)); err != nil {
		t.Fatal(err)
	}
	want := "open:main,up:main,open:custom,up:custom"
	if got := strings.Join(log, ","); got != want {
		t.Fatalf("order = %s, want %s", got, want)
	}
}

func TestUpLines_CustomOnlyWhenMainCurrent(t *testing.T) {
	var log []string
	if err := UpLines(fakeDeps(&log, rec(99), rec(1), true, nil)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(log, ","); got != "open:custom,up:custom" {
		t.Fatalf("got %s", got)
	}
}

func TestUpLines_IncompleteCutoverRunsNothing(t *testing.T) {
	var log []string
	err := UpLines(fakeDeps(&log, rec(83), none(), true, nil))
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("err=%v, want ErrRefused", err)
	}
	if len(log) != 0 {
		t.Fatalf("no migrator may be opened or run, got %v", log)
	}
	if !strings.Contains(err.Error(), "migrate force 80") {
		t.Fatalf("error must name the cutover step: %v", err)
	}
}

func TestUpLines_DirtyOrAheadRunsNothing(t *testing.T) {
	for name, st := range map[string][2]LineState{
		"dirty custom": {rec(99), dirty(2)}, "dirty main": {dirty(90), rec(3)},
		"ahead custom": {rec(99), rec(9)}, "ahead main": {rec(120), rec(3)},
	} {
		var log []string
		err := UpLines(fakeDeps(&log, st[0], st[1], true, nil))
		if !errors.Is(err, ErrRefused) || len(log) != 0 {
			t.Errorf("%s: err=%v log=%v", name, err, log)
		}
	}
}

func TestUpLines_MainFailureStopsBeforeCustom(t *testing.T) {
	var log []string
	err := UpLines(fakeDeps(&log, none(), none(), false, errors.New("boom")))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, e := range log {
		if e == "open:custom" || e == "up:custom" {
			t.Fatalf("custom line ran after main failed: %v", log)
		}
	}
}

func TestGuardMainUp_OnlyRefusesIncompleteCutover(t *testing.T) {
	var log []string
	if err := GuardMainUp(fakeDeps(&log, rec(83), none(), true, nil)); !errors.Is(err, ErrRefused) {
		t.Fatalf("incomplete cutover must be refused, got %v", err)
	}
	// Behind / fresh / dirty are not this guard's business (migrate itself reports dirty).
	for _, st := range [][2]LineState{{none(), none()}, {rec(80), none()}, {dirty(90), rec(3)}} {
		if err := GuardMainUp(fakeDeps(&log, st[0], st[1], true, nil)); err != nil {
			t.Errorf("unexpected refusal for %+v: %v", st, err)
		}
	}
	if len(log) != 0 {
		t.Fatalf("guard must not open migrators: %v", log)
	}
}

func TestForceLine_OnlySelectedLine(t *testing.T) {
	var log []string
	d := fakeDeps(&log, rec(83), rec(3), true, nil)
	if err := ForceLine(d, LineMain, 80); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(log, ","); got != "open:main,force:main" {
		t.Fatalf("force touched wrong line: %s", got)
	}
	log = nil
	if err := ForceLine(d, LineCustom, 2); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(log, ","); got != "open:custom,force:custom" {
		t.Fatalf("force touched wrong line: %s", got)
	}
}

func TestParseLine(t *testing.T) {
	for in, want := range map[string]Line{"": LineMain, "main": LineMain, "upstream": LineMain, "custom": LineCustom} {
		got, err := ParseLine(in)
		if err != nil || got != want {
			t.Errorf("ParseLine(%q)=%v,%v want %v", in, got, err, want)
		}
	}
	if _, err := ParseLine("bogus"); err == nil {
		t.Error("expected error for unknown line")
	}
}

// ─── Sources ─────────────────────────────────────────────────────────────────

func TestScanSource(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"000001_a.up.sql", "000001_a.down.sql", "000007_b.up.sql", "readme.md"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("select 1;"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	info, err := ScanSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Max != 7 || info.Dir == "" {
		t.Fatalf("info=%+v", info)
	}
	if _, err := ScanSource(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing dir must error")
	}
}

// openSource opens dir with golang-migrate's file source driver, which fails
// on a duplicate version (no database involved).
func openSource(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	drv, err := source.Open("file://" + abs)
	if err != nil {
		return err
	}
	return drv.Close()
}

// Positive control: the check really detects a duplicate version.
func TestOpenSource_DetectsDuplicateVersion(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"000001_a.up.sql", "000001_b.up.sql"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("select 1;"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := openSource(dir); err == nil {
		t.Fatal("two files with version 1 must fail to open")
	}
}

func TestShippedSources(t *testing.T) {
	mainDir, customDir := "../../migrations", "../../migrations_custom"
	for name, dir := range map[string]string{"main": mainDir, "custom": customDir} {
		if err := openSource(dir); err != nil {
			t.Errorf("%s source does not load cleanly (duplicate version?): %v", name, err)
		}
	}
	mi, err := ScanSource(mainDir)
	if err != nil {
		t.Fatal(err)
	}
	if mi.Max != RequiredSchemaVersion {
		t.Errorf("main source max %d != RequiredSchemaVersion %d", mi.Max, RequiredSchemaVersion)
	}
	ci, err := ScanSource(customDir)
	if err != nil {
		t.Fatal(err)
	}
	if ci.Max != CustomRequiredSchemaVersion {
		t.Errorf("custom source max %d != CustomRequiredSchemaVersion %d", ci.Max, CustomRequiredSchemaVersion)
	}
	if CustomRequiredSchemaVersion != 3 {
		t.Errorf("custom line must hold exactly the three custom migrations")
	}
	for _, n := range []string{"000001_nlm_notebooks", "000002_nlm_ingest_cursor", "000003_merge_memory_config"} {
		for _, d := range []string{".up.sql", ".down.sql"} {
			if _, err := os.Stat(filepath.Join(customDir, n+d)); err != nil {
				t.Errorf("custom line missing %s: %v", n+d, err)
			}
		}
	}
	// Main line holds upstream files only: no custom names.
	entries, _ := os.ReadDir(mainDir)
	for _, e := range entries {
		for _, bad := range []string{"nlm_notebooks", "nlm_ingest_cursor", "merge_memory_config"} {
			if strings.Contains(e.Name(), bad) {
				t.Errorf("main migrations/ must not contain custom file %s", e.Name())
			}
		}
	}
}

func TestCustomMigrationsTableDiffersFromMain(t *testing.T) {
	if CustomMigrationsTable == "" || CustomMigrationsTable == MainMigrationsTable {
		t.Fatalf("custom line needs its own version table, got %q", CustomMigrationsTable)
	}
	if MainMigrationsTable != "schema_migrations" {
		t.Fatalf("main table must stay upstream's default, got %q", MainMigrationsTable)
	}
}

// ─── Startup gate (gateway-schema-lines: startup schema check covers both lines) ───

// statefulDeps lets Up change the state so StartupCheck's re-read sees it.
func statefulDeps(log *[]string, m, c LineState, objs bool) Deps {
	d := fakeDeps(log, m, c, objs, nil)
	d.ReadState = func(l Line) (LineState, error) {
		if l == LineMain {
			return m, nil
		}
		return c, nil
	}
	d.NewMigrator = func(l Line) (Migrator, error) {
		*log = append(*log, "open:"+string(l))
		return &stateMig{line: l, log: log, set: func() {
			if l == LineMain {
				m = rec(99)
			} else {
				c = rec(3)
			}
		}}, nil
	}
	return d
}

type stateMig struct {
	line Line
	log  *[]string
	set  func()
}

func (s *stateMig) Up() error         { *s.log = append(*s.log, "up:"+string(s.line)); s.set(); return nil }
func (s *stateMig) Force(v int) error { return nil }
func (s *stateMig) Close()            {}

func TestStartupCheck(t *testing.T) {
	t.Run("custom behind without auto: refused naming custom line", func(t *testing.T) {
		var log []string
		_, err := StartupCheck(fakeDeps(&log, rec(99), rec(1), true, nil), false)
		if err == nil || !strings.Contains(err.Error(), "custom") || len(log) != 0 {
			t.Fatalf("err=%v log=%v", err, log)
		}
	})
	t.Run("upstream dirty: refused regardless of custom", func(t *testing.T) {
		var log []string
		for _, auto := range []bool{false, true} {
			_, err := StartupCheck(fakeDeps(&log, dirty(90), rec(3), true, nil), auto)
			if err == nil || len(log) != 0 {
				t.Fatalf("auto=%v err=%v log=%v", auto, err, log)
			}
		}
	})
	t.Run("incomplete cutover with auto-upgrade: refused, nothing runs", func(t *testing.T) {
		var log []string
		_, err := StartupCheck(fakeDeps(&log, rec(83), none(), true, nil), true)
		if err == nil || !strings.Contains(err.Error(), "migrate force 80") || len(log) != 0 {
			t.Fatalf("err=%v log=%v", err, log)
		}
	})
	t.Run("auto order: upstream then custom, then compatible", func(t *testing.T) {
		var log []string
		migrated, err := StartupCheck(statefulDeps(&log, none(), none(), false), true)
		if err != nil || !migrated {
			t.Fatalf("migrated=%v err=%v", migrated, err)
		}
		if got := strings.Join(log, ","); got != "open:main,up:main,open:custom,up:custom" {
			t.Fatalf("order=%s", got)
		}
	})
	t.Run("compatible: nothing runs", func(t *testing.T) {
		var log []string
		migrated, err := StartupCheck(fakeDeps(&log, rec(99), rec(3), true, nil), true)
		if err != nil || migrated || len(log) != 0 {
			t.Fatalf("migrated=%v err=%v log=%v", migrated, err, log)
		}
	})
}
