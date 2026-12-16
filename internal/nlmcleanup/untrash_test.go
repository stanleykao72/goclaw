package nlmcleanup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// ---- DriveClient.Untrash: the tool's second Drive write ----

func TestUntrash_PatchesTrashedFalseOnly(t *testing.T) {
	d := &fakeDoer{handler: func(req *http.Request, body string) *http.Response { return resp(200, `{"id":"x"}`) }}
	if err := newTestClient(d).Untrash(context.Background(), "FILE1"); err != nil {
		t.Fatalf("Untrash: %v", err)
	}
	if len(d.reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(d.reqs))
	}
	r := d.reqs[0]
	if r.Method != http.MethodPatch {
		t.Fatalf("method = %s, want PATCH", r.Method)
	}
	if !strings.Contains(r.URL, "/files/FILE1") {
		t.Fatalf("url = %s", r.URL)
	}
	// Exactly one field, nothing else (no name, parents, content...).
	if strings.TrimSpace(r.Body) != `{"trashed":false}` {
		t.Fatalf("body = %s, want exactly {\"trashed\":false}", r.Body)
	}
	if strings.Contains(r.URL, "addParents") || strings.Contains(r.URL, "removeParents") || strings.Contains(r.URL, "uploadType") {
		t.Fatalf("url carries extra mutation parameters: %s", r.URL)
	}
}

// ---- log parsing: only this tool's own format is accepted ----

func writeLog(t *testing.T, dir, name string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
}

const ts = `"at":"2026-12-14T08:00:00Z"`

func logL(id, state string) string {
	return fmt.Sprintf(`{"id":%q,"scope":"a1a1a1a1","state":%q,%s}`, id, state, ts)
}

func TestReadTrashedIDs_OnlyTrashedLinesOfOwnFormat(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "planned"), logL("a1", "trashed"), logL("a2", "planned"), logL("a2", "trashed"))
	writeLog(t, dir, "batch-00001.jsonl", logL("c1", "planned")) // planned only: never trashed as far as the log says
	writeLog(t, dir, "notes.jsonl", logL("zz", "trashed"))       // not a batch log
	writeLog(t, dir, "run-apply-1.log", logL("yy", "trashed"))   // not a batch log
	got, planned, err := readTrashedIDs(dir)
	if err != nil {
		t.Fatalf("readTrashedIDs: %v", err)
	}
	if strings.Join(got, ",") != "a1,a2" {
		t.Fatalf("ids = %v, want a1,a2 only", got)
	}
	if len(planned) != 1 || planned[0] != "c1" {
		t.Fatalf("plannedOnly = %v, want [c1]", planned)
	}
}

func TestReadTrashedIDs_RejectsForeignFormats(t *testing.T) {
	bad := map[string]string{
		"unknown field":      `{"id":"a1","state":"trashed","at":"2026-12-14T08:00:00Z","parents":["x"]}`,
		"missing state":      `{"id":"a1","at":"2026-12-14T08:00:00Z"}`,
		"unknown state":      `{"id":"a1","state":"deleted","at":"2026-12-14T08:00:00Z"}`,
		"empty id":           `{"id":"","state":"trashed","at":"2026-12-14T08:00:00Z"}`,
		"not json":           `a1`,
		"no timestamp":       `{"id":"a1","state":"trashed"}`,
		"bad timestamp":      `{"id":"a1","state":"trashed","at":"yesterday"}`,
		"id with whitespace": `{"id":"a 1","state":"trashed","at":"2026-12-14T08:00:00Z"}`,
		// Whitelist [A-Za-z0-9_-]: anything else is not a Drive file id.
		"id with dot":       `{"id":"a.1","state":"trashed","at":"2026-12-14T08:00:00Z"}`,
		"id with slash":     `{"id":"a/../b","state":"trashed","at":"2026-12-14T08:00:00Z"}`,
		"id with semicolon": `{"id":"a;b","state":"trashed","at":"2026-12-14T08:00:00Z"}`,
		"id with colon":     `{"id":"a:b","state":"trashed","at":"2026-12-14T08:00:00Z"}`,
		"id with unicode":   `{"id":"文件1","state":"trashed","at":"2026-12-14T08:00:00Z"}`,
		"id with newline":   `{"id":"a\n1","state":"trashed","at":"2026-12-14T08:00:00Z"}`,
		"id with percent":   `{"id":"a%2F1","state":"trashed","at":"2026-12-14T08:00:00Z"}`,
	}
	for name, line := range bad {
		dir := t.TempDir()
		writeLog(t, dir, "batch-00000.jsonl", logL("ok", "trashed"), line)
		if _, _, err := readTrashedIDs(dir); err == nil {
			t.Errorf("%s: foreign/malformed line accepted", name)
		}
	}
	if _, _, err := readTrashedIDs(t.TempDir()); err == nil {
		t.Error("an empty directory (no batch logs) must be an error, not a no-op")
	}
}

// ---- Untrash run ----

type fakeRestorer struct {
	mu       sync.Mutex
	restored []string
	err      map[string]error
	ops      []string
	trashed  map[string]bool // what GetMeta reports
	metaErr  map[string]error
}

func (f *fakeRestorer) GetMeta(ctx context.Context, id string) (File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "getmeta:"+id)
	if e := f.metaErr[id]; e != nil {
		return File{}, e
	}
	return File{ID: id, Trashed: f.trashed[id]}, nil
}

// A planned-only id was sent to Drive or not; only Drive knows, so ask it.
func TestUntrash_PlannedOnlyRestoredOnlyWhenTrashed(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("p1", "planned"), logL("p2", "planned"))
	f := &fakeRestorer{trashed: map[string]bool{"p1": true}}
	rep, err := Untrash(context.Background(), f, untrashCfg(t, dir, true))
	if err != nil {
		t.Fatalf("Untrash: %v", err)
	}
	if strings.Join(f.restored, ",") != "p1" {
		t.Fatalf("restored = %v, want p1 only", f.restored)
	}
	if rep.PlannedOnly != 2 || rep.Restored != 1 || rep.NotTrashed != 1 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

// One failed restore among successes must still fail the run.
func TestUntrash_AnyRestoreFailureIsAnError(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "trashed"), logL("a2", "trashed"), logL("a3", "trashed"))
	f := &fakeRestorer{err: map[string]error{"a2": errors.New("boom")}}
	rep, err := Untrash(context.Background(), f, untrashCfg(t, dir, true))
	if err == nil {
		t.Fatal("a failed restore must be an error")
	}
	if rep.Restored != 2 || rep.Failed != 1 {
		t.Fatalf("report = %+v", rep)
	}
}

// The post-run conflicts file can name a planned-only id.
func TestUntrash_PlannedOnlyListedInOnlyIDs(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "trashed"), logL("p1", "planned"))
	f := &fakeRestorer{trashed: map[string]bool{"p1": true}}
	cfg := untrashCfg(t, dir, true)
	cfg.OnlyIDs = map[string]struct{}{"p1": {}}
	rep, err := Untrash(context.Background(), f, cfg)
	if err != nil {
		t.Fatalf("Untrash: %v", err)
	}
	if strings.Join(f.restored, ",") != "p1" || rep.NotInLog != 0 {
		t.Fatalf("restored = %v, report = %+v", f.restored, rep)
	}
}

func TestUntrash_PlannedOnlyFailureIsAnError(t *testing.T) {
	for name, f := range map[string]*fakeRestorer{
		"metadata": {metaErr: map[string]error{"p1": errors.New("boom")}},
		"restore":  {trashed: map[string]bool{"p1": true}, err: map[string]error{"p1": errors.New("boom")}},
	} {
		dir := t.TempDir()
		writeLog(t, dir, "batch-00000.jsonl", logL("p1", "planned"))
		rep, err := Untrash(context.Background(), f, untrashCfg(t, dir, true))
		if err == nil {
			t.Errorf("%s: unresolved planned-only id must be an error", name)
		}
		if rep.Failed != 1 || rep.Restored != 0 {
			t.Errorf("%s: report = %+v", name, rep)
		}
	}
}

func TestUntrash_PlannedOnlyDryRunSendsNothing(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("p1", "planned"))
	f := &fakeRestorer{}
	if _, err := Untrash(context.Background(), f, untrashCfg(t, dir, false)); err != nil {
		t.Fatalf("Untrash: %v", err)
	}
	if len(f.ops) != 0 {
		t.Fatalf("ops = %v, want none", f.ops)
	}
}

func (f *fakeRestorer) Untrash(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "untrash:"+id)
	if e := f.err[id]; e != nil {
		return e
	}
	f.restored = append(f.restored, id)
	return nil
}

func untrashCfg(t *testing.T, dir string, apply bool) UntrashConfig {
	return UntrashConfig{LogDir: dir, Apply: apply, Wait: func(context.Context) error { return nil }}
}

func TestUntrash_DryRunTouchesNothing(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "planned"), logL("a1", "trashed"))
	f := &fakeRestorer{}
	rep, err := Untrash(context.Background(), f, untrashCfg(t, dir, false))
	if err != nil {
		t.Fatalf("Untrash: %v", err)
	}
	if len(f.restored) != 0 || len(f.ops) != 0 {
		t.Fatalf("dry-run called Drive: %v", f.ops)
	}
	if rep.Candidates != 1 || rep.Restored != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if logs, _ := filepath.Glob(filepath.Join(dir, "restore-*.jsonl")); len(logs) != 0 {
		t.Fatalf("dry-run wrote restore logs: %v", logs)
	}
}

// Trashed ids are restored; a planned-only id that Drive does not report as
// trashed is left alone.
func TestUntrash_OnlyTrashedIDsAreRestored(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "planned"), logL("a1", "trashed"), logL("p1", "planned"))
	writeLog(t, dir, "batch-00001.jsonl", logL("b1", "planned"), logL("b1", "trashed"))
	f := &fakeRestorer{}
	rep, err := Untrash(context.Background(), f, untrashCfg(t, dir, true))
	if err != nil {
		t.Fatalf("Untrash: %v", err)
	}
	sort.Strings(f.restored)
	if strings.Join(f.restored, ",") != "a1,b1" {
		t.Fatalf("restored = %v, want exactly a1,b1 (p1 is not in the trash)", f.restored)
	}
	if rep.Restored != 2 || rep.PlannedOnly != 1 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestUntrash_EveryCallIsPrecededByWait(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "trashed"), logL("a2", "trashed"), logL("a3", "trashed"))
	f := &fakeRestorer{}
	cfg := untrashCfg(t, dir, true)
	cfg.Wait = func(context.Context) error {
		f.mu.Lock()
		f.ops = append(f.ops, "wait")
		f.mu.Unlock()
		return nil
	}
	if _, err := Untrash(context.Background(), f, cfg); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.ops, " "); got != "wait untrash:a1 wait untrash:a2 wait untrash:a3" {
		t.Fatalf("ops = %s", got)
	}
}

func TestUntrash_WritesRestoreLogAndResumes(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "trashed"), logL("a2", "trashed"), logL("a3", "trashed"))
	ctx, cancel := context.WithCancel(context.Background())
	f := &fakeRestorer{}
	cfg := untrashCfg(t, dir, true)
	n := 0
	cfg.Wait = func(c context.Context) error {
		n++
		if n == 3 { // interrupt before the third restore
			cancel()
		}
		return c.Err()
	}
	rep, err := Untrash(ctx, f, cfg)
	// Ids are left in the trash, so the run must not report success.
	if !errors.Is(err, ErrRestoreInterrupted) {
		t.Fatalf("interrupted run: err = %v, want ErrRestoreInterrupted", err)
	}
	if !rep.Interrupted || strings.Join(f.restored, ",") != "a1,a2" {
		t.Fatalf("report = %+v restored = %v", rep, f.restored)
	}
	logs, _ := filepath.Glob(filepath.Join(dir, "restore-*.jsonl"))
	if len(logs) != 1 {
		t.Fatalf("restore logs = %v", logs)
	}
	raw, _ := os.ReadFile(logs[0])
	for _, want := range []string{`"id":"a1"`, `"state":"planned"`, `"state":"restored"`, `"at":"20`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("restore log missing %s:\n%s", want, raw)
		}
	}
	// Resume: a1,a2 already restored → only a3 is sent.
	f2 := &fakeRestorer{}
	rep2, err := Untrash(context.Background(), f2, untrashCfg(t, dir, true))
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if strings.Join(f2.restored, ",") != "a3" || rep2.AlreadyRestored != 2 {
		t.Fatalf("resume restored = %v report = %+v", f2.restored, rep2)
	}
	// The restore logs must never be mistaken for batch logs by readTrashedIDs.
	ids, _, err := readTrashedIDs(dir)
	if err != nil || len(ids) != 3 {
		t.Fatalf("batch ids after restore logs exist = %v err=%v", ids, err)
	}
}

func TestUntrash_QuotaStopsAndFailuresAbort(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "trashed"), logL("a2", "trashed"), logL("a3", "trashed"))
	f := &fakeRestorer{err: map[string]error{"a1": fmt.Errorf("x: %w", ErrQuotaExhausted)}}
	if _, err := Untrash(context.Background(), f, untrashCfg(t, dir, true)); !errors.Is(err, ErrQuotaExhausted) {
		t.Fatalf("err = %v, want ErrQuotaExhausted", err)
	}
	if len(f.ops) != 1 {
		t.Fatalf("ops = %v, want to stop at the first quota error", f.ops)
	}

	dir2 := t.TempDir()
	writeLog(t, dir2, "batch-00000.jsonl", logL("a1", "trashed"), logL("a2", "trashed"), logL("a3", "trashed"))
	f2 := &fakeRestorer{err: map[string]error{"a1": errors.New("500"), "a2": errors.New("500"), "a3": errors.New("500")}}
	cfg := untrashCfg(t, dir2, true)
	cfg.MaxConsecutiveErrors = 2
	if _, err := Untrash(context.Background(), f2, cfg); err == nil {
		t.Fatal("repeated failures must abort")
	}
	if len(f2.ops) != 2 {
		t.Fatalf("ops = %v, want abort after 2 consecutive failures", f2.ops)
	}
}

// ---- --only-ids-file ----

func TestReadIDsFile_WhitelistAndComments(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ids.txt")
	if err := os.WriteFile(p, []byte("# conflicts from verify\n\na1\n  a2  \nB_3-x\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	ids, err := ReadIDsFile(p)
	if err != nil {
		t.Fatalf("ReadIDsFile: %v", err)
	}
	if strings.Join(ids, ",") != "a1,a2,B_3-x" {
		t.Fatalf("ids = %v", ids)
	}
	for name, content := range map[string]string{
		"bad char":   "a1\na.b\n",
		"empty file": "\n# nothing\n",
		"two ids":    "a1 a2\n",
		"path":       "../etc\n",
	} {
		bp := filepath.Join(t.TempDir(), "bad.txt")
		if err := os.WriteFile(bp, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadIDsFile(bp); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ReadIDsFile(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing file accepted")
	}
}

// Only ids that are BOTH in the list AND have a trashed line in the batch logs
// are restored; a listed id the logs do not know is never touched.
func TestUntrash_OnlyIDsFilterRestoresIntersectionOnly(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "trashed"), logL("a2", "trashed"), logL("a3", "trashed"), logL("p1", "planned"))
	f := &fakeRestorer{}
	cfg := untrashCfg(t, dir, true)
	cfg.OnlyIDs = map[string]struct{}{"a2": {}, "ghost": {}, "p1": {}, "foreign-file-id": {}}
	rep, err := Untrash(context.Background(), f, cfg)
	if err != nil {
		t.Fatalf("Untrash: %v", err)
	}
	if strings.Join(f.restored, ",") != "a2" {
		t.Fatalf("restored = %v, want only a2 (a1,a3 not listed; ghost/foreign not in the logs; p1 not in the trash)", f.restored)
	}
	for _, op := range f.ops {
		if strings.Contains(op, "ghost") || strings.Contains(op, "foreign") || op == "untrash:p1" {
			t.Fatalf("touched an id it must not: %v", f.ops)
		}
	}
	if rep.Candidates != 1 || rep.Restored != 1 || rep.NotInLog != 2 || rep.NotTrashed != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 restored, 2 listed ids not in the logs, p1 not trashed", rep)
	}
}

func TestUntrash_OnlyIDsDryRunTouchesNothing(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "trashed"), logL("a2", "trashed"))
	f := &fakeRestorer{}
	cfg := untrashCfg(t, dir, false)
	cfg.OnlyIDs = map[string]struct{}{"a1": {}}
	rep, err := Untrash(context.Background(), f, cfg)
	if err != nil || len(f.ops) != 0 || rep.Candidates != 1 {
		t.Fatalf("rep=%+v err=%v ops=%v", rep, err, f.ops)
	}
}

// verify-log writes the conflicting ids in a file the restore mode can read.
func TestWriteConflictIDs_RoundTripsIntoOnlyIDsFile(t *testing.T) {
	dir := t.TempDir()
	path, err := WriteConflictIDs(dir, []string{"a2", "c1"})
	if err != nil {
		t.Fatalf("WriteConflictIDs: %v", err)
	}
	if filepath.Dir(path) != dir || !strings.HasPrefix(filepath.Base(path), "conflicts-") {
		t.Fatalf("path = %s", path)
	}
	ids, err := ReadIDsFile(path)
	if err != nil || strings.Join(ids, ",") != "a2,c1" {
		t.Fatalf("round trip = %v err=%v", ids, err)
	}
	// Never overwrites an earlier file.
	p2, err := WriteConflictIDs(dir, []string{"zz"})
	if err != nil || p2 == path {
		t.Fatalf("second write p2=%s err=%v (must be a new file)", p2, err)
	}
	if _, err := WriteConflictIDs(dir, nil); err == nil {
		t.Error("writing an empty conflict list must be an error (an empty list is not a valid ids file)")
	}
	// The conflicts file must not be mistaken for a batch or restore log.
	writeLog(t, dir, "batch-00000.jsonl", logL("a2", "trashed"))
	if got, _, err := readTrashedIDs(dir); err != nil || strings.Join(got, ",") != "a2" {
		t.Fatalf("readTrashedIDs with a conflicts file present = %v err=%v", got, err)
	}
}

func TestUntrash_RequiresLogDir(t *testing.T) {
	if _, err := Untrash(context.Background(), &fakeRestorer{}, UntrashConfig{}); err == nil {
		t.Fatal("missing log dir must be an error")
	}
}
