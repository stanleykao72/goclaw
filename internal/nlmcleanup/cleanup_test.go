package nlmcleanup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	scopeA = "b8009f3f"
	scopeB = "83afedce"
)

var t0 = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// fakeDrive is an in-memory folder. ListFolder pages 2 at a time so paging is
// exercised; trashed files vanish from listings (like trashed=false queries).
type fakeDrive struct {
	mu          sync.Mutex
	folderFound bool
	files       []File
	content     map[string]string // id → exported text (default "")
	exportErr   map[string]error
	trashed     []string
	exports     []string
	onTrash     func(id string) // hook (e.g. cancel ctx)
	trashErr    error
	exportAll   error // returned by every ExportText when set
	ops         []string
	onExport    func(id string)
	meta        map[string]File // GetMeta overrides (live metadata that differs from the listing)
	metaErr     map[string]error
}

func (d *fakeDrive) GetMeta(ctx context.Context, id string) (File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ops = append(d.ops, "meta:"+id)
	if err := d.metaErr[id]; err != nil {
		return File{}, err
	}
	if m, ok := d.meta[id]; ok {
		return m, nil
	}
	for _, f := range d.files {
		if f.ID == id {
			for _, tid := range d.trashed {
				if tid == id {
					f.Trashed = true
				}
			}
			return f, nil
		}
	}
	return File{}, fmt.Errorf("meta: %s not found", id)
}

// fakePointers is a mutable stand-in for nlm_notebooks.drive_doc_id.
type fakePointers struct {
	mu  sync.Mutex
	ids map[string]struct{}
	err error
}

func newFakePointers(ids ...string) *fakePointers {
	p := &fakePointers{ids: map[string]struct{}{}}
	for _, id := range ids {
		p.ids[id] = struct{}{}
	}
	return p
}

func (p *fakePointers) add(id string) {
	p.mu.Lock()
	p.ids[id] = struct{}{}
	p.mu.Unlock()
}

func (p *fakePointers) Referenced(ctx context.Context, id string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return false, p.err
	}
	_, ok := p.ids[id]
	return ok, nil
}

func (p *fakePointers) All(ctx context.Context) (map[string]struct{}, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	out := map[string]struct{}{}
	for id := range p.ids {
		out[id] = struct{}{}
	}
	return out, nil
}

func (d *fakeDrive) FindFolderPath(ctx context.Context, path []string) (string, bool, error) {
	d.mu.Lock()
	d.ops = append(d.ops, "find")
	d.mu.Unlock()
	return "folder-1", d.folderFound, nil
}

func (d *fakeDrive) ListFolder(ctx context.Context, folderID, pageToken string) ([]File, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ops = append(d.ops, "list")
	var live []File
	for _, f := range d.files {
		isTrashed := false
		for _, id := range d.trashed {
			if id == f.ID {
				isTrashed = true
			}
		}
		if !isTrashed {
			live = append(live, f)
		}
	}
	start := 0
	if pageToken != "" {
		start, _ = strconv.Atoi(pageToken)
	}
	end := start + 2
	next := strconv.Itoa(end)
	if end >= len(live) {
		end = len(live)
		next = ""
	}
	if start > len(live) {
		start = len(live)
	}
	return append([]File(nil), live[start:end]...), next, nil
}

func (d *fakeDrive) ExportText(ctx context.Context, id string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.exports = append(d.exports, id)
	d.ops = append(d.ops, "export:"+id)
	if d.onExport != nil {
		d.mu.Unlock()
		d.onExport(id)
		d.mu.Lock()
	}
	if d.exportAll != nil {
		return "", d.exportAll
	}
	if err := d.exportErr[id]; err != nil {
		return "", err
	}
	return d.content[id], nil
}

func (d *fakeDrive) Trash(ctx context.Context, id string) error {
	d.mu.Lock()
	if d.trashErr != nil {
		d.mu.Unlock()
		return d.trashErr
	}
	d.trashed = append(d.trashed, id)
	d.ops = append(d.ops, "trash:"+id)
	hook := d.onTrash
	d.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	return nil
}

func (d *fakeDrive) trashedIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.trashed...)
}

func blankDoc(id, name string, day int) File {
	c := t0.AddDate(0, 0, day)
	return File{ID: id, Name: name, MimeType: mimeGoogleDoc, Created: c, Modified: c}
}

func baseConfig(t *testing.T) Config {
	return Config{
		FolderPath:     []string{"goclaw-memory", "esmith", "user"},
		ScopeID8s:      []string{scopeA, scopeB},
		Exclude:        map[string]struct{}{"keep-1": {}},
		Pointers:       newFakePointers("keep-1"),
		CreatedBefore:  t0.AddDate(0, 1, 0),
		ContentCheck:   ContentAll,
		SamplePerScope: 2,
		BatchSize:      2,
		LogDir:         t.TempDir(),
		Wait:           func(context.Context) error { return nil },
	}
}

func standardDrive() *fakeDrive {
	return &fakeDrive{
		folderFound: true,
		content:     map[string]string{"nonempty-1": "hello", "bom-1": "\uFEFF  \n"},
		files: []File{
			blankDoc("a1", "user-"+scopeA+"-王小明", 0),
			blankDoc("a2", "user-"+scopeA+"-王小明", 0),
			blankDoc("b1", "user-"+scopeB+"-李大華", 1),
			blankDoc("keep-1", "user-"+scopeA+"-王小明", 0), // excluded (in nlm_notebooks)
			blankDoc("other-1", "user-ffffffff-別人", 0),   // not a failing scope
			blankDoc("nodash-1", "user-"+scopeA, 0),      // exact name, no dash → uncertain
			{ID: "folder-x", Name: "user-" + scopeA + "-x", MimeType: "application/vnd.google-apps.folder", Created: t0, Modified: t0},
			{ID: "mod-1", Name: "user-" + scopeA + "-被改過", MimeType: mimeGoogleDoc, Created: t0, Modified: t0.Add(time.Hour)},
			blankDoc("nonempty-1", "user-"+scopeA+"-有內文", 0),
			blankDoc("bom-1", "user-"+scopeB+"-只有BOM", 2),
		},
	}
}

func TestDryRun_ReportsDistributionAndWritesNothing(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.ContentCheck = ContentSample

	rep, err := New(d, cfg).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(d.trashedIDs()) != 0 {
		t.Fatalf("dry-run trashed %v", d.trashedIDs())
	}
	entries, _ := os.ReadDir(cfg.LogDir)
	if len(entries) != 0 {
		t.Fatalf("dry-run wrote %d files into LogDir", len(entries))
	}
	if rep.Listed != 10 {
		t.Fatalf("Listed = %d, want 10", rep.Listed)
	}
	// Candidates: a1 a2 b1 nonempty-1 bom-1 (metadata-level: right doc, right prefix,
	// unmodified, not excluded). nonempty-1 is only caught by the content check.
	if rep.Matched != 5 {
		t.Fatalf("Matched = %d, want 5", rep.Matched)
	}
	if rep.ByScope[scopeA] != 3 || rep.ByScope[scopeB] != 2 {
		t.Fatalf("ByScope = %v", rep.ByScope)
	}
	if rep.ByDay["2026-12-03"] != 3 || rep.ByDay["2026-12-04"] != 1 || rep.ByDay["2026-12-05"] != 1 {
		t.Fatalf("ByDay = %v", rep.ByDay)
	}
	for reason, want := range map[string]int{
		SkipExcluded: 1, SkipNameNoDash: 1, SkipNotGoogleDoc: 1, SkipModified: 1, SkipNameNoMatch: 1,
	} {
		if rep.Skipped[reason] != want {
			t.Fatalf("Skipped[%s] = %d, want %d (all: %v)", reason, rep.Skipped[reason], want, rep.Skipped)
		}
	}
	// sample mode: at most SamplePerScope exports per scope, never all.
	if len(d.exports) > 2*len(cfg.ScopeID8s) {
		t.Fatalf("sample mode exported %d files", len(d.exports))
	}
	if rep.Trashed != 0 || rep.Estimate.TrashCalls != 5 {
		t.Fatalf("Trashed=%d Estimate=%+v", rep.Trashed, rep.Estimate)
	}
}

func TestDryRun_SampleFindsNonEmptyDocIsReported(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.ContentCheck = ContentSample
	cfg.SamplePerScope = 10 // sample everything so the non-empty doc is hit
	rep, err := New(d, cfg).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.SampleNonEmpty != 1 {
		t.Fatalf("SampleNonEmpty = %d, want 1 (nonempty-1)", rep.SampleNonEmpty)
	}
}

func TestApply_TrashesOnlyQualifyingAndLogsBatches(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true

	rep, err := New(d, cfg).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := strings.Join(d.trashedIDs(), ",")
	if got != "a1,a2,b1,bom-1" {
		t.Fatalf("trashed = %s, want a1,a2,b1,bom-1", got)
	}
	for _, protected := range []string{"keep-1", "other-1", "nodash-1", "folder-x", "mod-1", "nonempty-1"} {
		for _, id := range d.trashedIDs() {
			if id == protected {
				t.Fatalf("protected file %s was trashed", protected)
			}
		}
	}
	if rep.Trashed != 4 || rep.Skipped[SkipContentNonEmpty] != 1 {
		t.Fatalf("Trashed=%d Skipped=%v", rep.Trashed, rep.Skipped)
	}
	// BatchSize 2 → 2 batch logs.
	logs, _ := filepath.Glob(filepath.Join(cfg.LogDir, "batch-*.jsonl"))
	if len(logs) != 2 {
		t.Fatalf("batch logs = %v, want 2", logs)
	}
	b1, _ := os.ReadFile(logs[0])
	for _, want := range []string{`"id":"a1"`, `"id":"a2"`, `"state":"planned"`, `"state":"trashed"`} {
		if !strings.Contains(string(b1), want) {
			t.Fatalf("batch 1 log missing %s:\n%s", want, b1)
		}
	}
	// Write-ahead per file: an id's planned line precedes its trashed line, and
	// the trashed line carries a timestamp.
	plannedAt, trashedAt := map[string]int{}, map[string]int{}
	for i, l := range strings.Split(strings.TrimSpace(string(b1)), "\n") {
		switch {
		case strings.Contains(l, `"state":"planned"`):
			plannedAt[idOf(l)] = i
		case strings.Contains(l, `"state":"trashed"`):
			trashedAt[idOf(l)] = i
			if !strings.Contains(l, `"at":"20`) {
				t.Fatalf("trashed line has no timestamp: %s", l)
			}
		}
	}
	for id, ti := range trashedAt {
		if pi, ok := plannedAt[id]; !ok || pi >= ti {
			t.Fatalf("%s: planned line (%v) must precede trashed line (%d)\n%s", id, plannedAt, ti, b1)
		}
	}
	// The log must not carry the user's display name (personal data).
	for _, l := range logs {
		raw, _ := os.ReadFile(l)
		for _, name := range []string{"王小明", "李大華"} {
			if strings.Contains(string(raw), name) {
				t.Fatalf("batch log %s contains display name %q", l, name)
			}
		}
	}
}

func idOf(line string) string {
	i := strings.Index(line, `"id":"`)
	if i < 0 {
		return ""
	}
	rest := line[i+len(`"id":"`):]
	return rest[:strings.Index(rest, `"`)]
}

func TestApply_ContentCheckErrorSkipsAndCounts(t *testing.T) {
	d := standardDrive()
	d.exportErr = map[string]error{"a2": errors.New("export 500")}
	cfg := baseConfig(t)
	cfg.Apply = true
	rep, err := New(d, cfg).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, id := range d.trashedIDs() {
		if id == "a2" {
			t.Fatal("a2 trashed although its content check failed (uncertain must skip)")
		}
	}
	if rep.Skipped[SkipContentCheckError] != 1 {
		t.Fatalf("Skipped = %v", rep.Skipped)
	}
}

func TestApply_RequiresAllContentCheckAndNonEmptyExclusions(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true
	cfg.ContentCheck = ContentSample
	if _, err := New(d, cfg).Run(context.Background()); err == nil {
		t.Fatal("apply with sample content check must be refused")
	}
	cfg = baseConfig(t)
	cfg.Apply = true
	cfg.Pointers = nil
	if _, err := New(d, cfg).Run(context.Background()); err == nil {
		t.Fatal("apply without a live pointer checker must be refused")
	}
	cfg = baseConfig(t)
	cfg.Apply = true
	cfg.Exclude = nil
	if _, err := New(d, cfg).Run(context.Background()); err == nil {
		t.Fatal("apply with an empty exclusion list must be refused")
	}
	if len(d.trashedIDs()) != 0 {
		t.Fatalf("refused runs trashed %v", d.trashedIDs())
	}
}

func TestRun_FolderMissingIsError(t *testing.T) {
	d := standardDrive()
	d.folderFound = false
	if _, err := New(d, baseConfig(t)).Run(context.Background()); err == nil {
		t.Fatal("missing folder must be an error (the tool never creates folders)")
	}
}

func TestApply_MaxTrashStops(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true
	cfg.MaxTrash = 3
	rep, err := New(d, cfg).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Trashed != 3 || len(d.trashedIDs()) != 3 {
		t.Fatalf("Trashed=%d ids=%v, want 3", rep.Trashed, d.trashedIDs())
	}
}

// Interrupt then re-run: files already trashed vanish from the listing, so the
// second run finishes the rest and never trashes anything twice.
func TestApply_InterruptAndResume(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true

	ctx, cancel := context.WithCancel(context.Background())
	d.onTrash = func(id string) {
		if id == "a2" { // interrupt after the first batch (a1,a2)
			cancel()
		}
	}
	rep1, err := New(d, cfg).Run(ctx)
	if err == nil && !rep1.Interrupted {
		t.Fatal("expected an interrupted first run")
	}
	first := len(d.trashedIDs())
	if first == 0 || first >= 4 {
		t.Fatalf("first run trashed %d, want a partial run", first)
	}

	d.onTrash = nil
	cfg2 := baseConfig(t)
	cfg2.Apply = true
	if _, err := New(d, cfg2).Run(context.Background()); err != nil {
		t.Fatalf("resume Run: %v", err)
	}
	seen := map[string]int{}
	for _, id := range d.trashedIDs() {
		seen[id]++
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("%s trashed %d times", id, n)
		}
	}
	if len(seen) != 4 {
		t.Fatalf("after resume trashed %v, want 4 distinct", seen)
	}
}

func TestApply_TrashErrorStopsAndReports(t *testing.T) {
	d := standardDrive()
	d.trashErr = fmt.Errorf("drive 403")
	cfg := baseConfig(t)
	cfg.Apply = true
	rep, err := New(d, cfg).Run(context.Background())
	if err == nil {
		t.Fatal("a trash error must surface")
	}
	if rep.Trashed != 0 {
		t.Fatalf("Trashed = %d", rep.Trashed)
	}
}

// MINOR-4: quota exhaustion in ANY stage stops the run with an error instead
// of spinning through every remaining candidate.
func TestRun_QuotaExhaustedStopsInSampleAndApply(t *testing.T) {
	for _, apply := range []bool{false, true} {
		d := standardDrive()
		d.exportAll = fmt.Errorf("export: %w", ErrQuotaExhausted)
		cfg := baseConfig(t)
		cfg.Apply = apply
		if !apply {
			cfg.ContentCheck = ContentSample
		}
		_, err := New(d, cfg).Run(context.Background())
		if !errors.Is(err, ErrQuotaExhausted) {
			t.Fatalf("apply=%v: err = %v, want ErrQuotaExhausted", apply, err)
		}
		if len(d.exports) != 1 {
			t.Fatalf("apply=%v: %d exports after quota error, want 1 (stop at once)", apply, len(d.exports))
		}
	}
}

func TestApply_ConsecutiveExportErrorsAbort(t *testing.T) {
	d := standardDrive()
	d.exportAll = errors.New("export 500")
	cfg := baseConfig(t)
	cfg.Apply = true
	cfg.MaxConsecutiveErrors = 2
	_, err := New(d, cfg).Run(context.Background())
	if err == nil {
		t.Fatal("repeated export errors must abort the run with an error")
	}
	if len(d.exports) != 2 {
		t.Fatalf("exports = %d, want 2 (abort at the threshold)", len(d.exports))
	}
}

// ---- MAJOR-1: the service can adopt a listed orphan while the run is going ----

func trashedSet(d *fakeDrive) map[string]bool {
	m := map[string]bool{}
	for _, id := range d.trashedIDs() {
		m[id] = true
	}
	return m
}

// A pointer appears for a2 AFTER the listing and the initial exclusion
// snapshot, before the run reaches a2: it must be rechecked and skipped.
func TestApply_PointerAddedAfterListingIsSkipped(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true
	ptr := cfg.Pointers.(*fakePointers)
	d.onExport = func(id string) {
		if id == "a1" {
			ptr.add("a2") // service adopts a2 while we are busy with a1
		}
	}
	rep, err := New(d, cfg).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if trashedSet(d)["a2"] {
		t.Fatal("a2 was trashed although a pointer to it appeared after the listing")
	}
	if rep.Skipped[SkipReferencedLate] != 1 {
		t.Fatalf("Skipped = %v, want referenced_late=1", rep.Skipped)
	}
}

// Adoption between the export and the trash call must still be caught (the
// pointer is checked again immediately before trashing).
func TestApply_PointerAddedBetweenExportAndTrashIsSkipped(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true
	ptr := cfg.Pointers.(*fakePointers)
	d.onExport = func(id string) {
		if id == "a1" {
			ptr.add("a1")
		}
	}
	if _, err := New(d, cfg).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if trashedSet(d)["a1"] {
		t.Fatal("a1 trashed although a pointer appeared right after its export")
	}
}

// Each file is exported and trashed back to back (not all exports first).
func TestApply_ExportAndTrashAreInterleavedPerFile(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true
	if _, err := New(d, cfg).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var seq []string
	for _, op := range d.ops {
		if strings.HasPrefix(op, "export:") || strings.HasPrefix(op, "trash:") {
			seq = append(seq, op)
		}
	}
	got := strings.Join(seq, " ")
	if !strings.HasPrefix(got, "export:a1 trash:a1 export:a2 trash:a2 export:b1 trash:b1") {
		t.Fatalf("ops = %s, want export/trash interleaved per file", got)
	}
}

func TestApply_ModifiedOrTrashedSinceListingIsSkipped(t *testing.T) {
	d := standardDrive()
	a1 := d.files[0]
	a1.Modified = a1.Created.Add(time.Hour) // somebody appended after the listing
	a2 := d.files[1]
	a2.Trashed = true // already trashed by someone else
	d.meta = map[string]File{"a1": a1, "a2": a2}
	cfg := baseConfig(t)
	cfg.Apply = true
	rep, err := New(d, cfg).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := trashedSet(d)
	if got["a1"] || got["a2"] {
		t.Fatalf("trashed = %v: a1 (modified) and a2 (trashed) must be skipped", d.trashedIDs())
	}
	if rep.Skipped[SkipModified] < 1 || rep.Skipped[SkipTrashedMeanwhile] != 1 {
		t.Fatalf("Skipped = %v", rep.Skipped)
	}
}

func TestApply_CreatedBeforeIsRequiredAndFilters(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true
	cfg.CreatedBefore = time.Time{}
	if _, err := New(d, cfg).Run(context.Background()); err == nil {
		t.Fatal("apply without CreatedBefore must be refused")
	}

	// Cutoff between day 0 and day 1: only the day-0 docs (a1, a2, nonempty-1) qualify.
	cfg = baseConfig(t)
	cfg.Apply = true
	cfg.CreatedBefore = t0.AddDate(0, 0, 1)
	rep, err := New(d, cfg).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := strings.Join(d.trashedIDs(), ","); got != "a1,a2" {
		t.Fatalf("trashed = %s, want a1,a2 (b1/bom-1 are newer than the cutoff)", got)
	}
	if rep.Skipped[SkipTooNew] != 2 {
		t.Fatalf("Skipped = %v, want too_new=2", rep.Skipped)
	}
}

// After the run, every id in the batch logs is compared with the CURRENT
// pointer table; any overlap fails the run and is listed.
func TestApply_PostRunVerificationFailsOnPointerOverlap(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true
	ptr := cfg.Pointers.(*fakePointers)
	d.onTrash = func(id string) {
		if id == "b1" {
			ptr.add("b1") // adopted right after we trashed it (cannot be prevented by a pre-check)
		}
	}
	rep, err := New(d, cfg).Run(context.Background())
	if !errors.Is(err, ErrPointerConflict) {
		t.Fatalf("err = %v, want ErrPointerConflict", err)
	}
	if len(rep.Conflicts) != 1 || rep.Conflicts[0] != "b1" {
		t.Fatalf("Conflicts = %v, want [b1]", rep.Conflicts)
	}
	if !strings.Contains(err.Error(), "b1") {
		t.Fatalf("error must list the conflicting id: %v", err)
	}
}

func TestApply_NoPointerOverlapIsRefusedUnlessOverridden(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true
	cfg.Exclude = map[string]struct{}{"someone-else": {}} // nothing in this folder is referenced
	cfg.Pointers = newFakePointers("someone-else")
	if _, err := New(d, cfg).Run(context.Background()); err == nil {
		t.Fatal("apply with zero excluded_by_pointer matches must be refused (wrong database?)")
	}
	if len(d.trashedIDs()) != 0 {
		t.Fatalf("refused run trashed %v", d.trashedIDs())
	}
	cfg.AllowNoPointerOverlap = true
	if _, err := New(d, cfg).Run(context.Background()); err != nil {
		t.Fatalf("explicit override must be accepted: %v", err)
	}
}

func TestApply_PointerQueryErrorAborts(t *testing.T) {
	d := standardDrive()
	cfg := baseConfig(t)
	cfg.Apply = true
	cfg.Pointers.(*fakePointers).err = errors.New("db down")
	if _, err := New(d, cfg).Run(context.Background()); err == nil {
		t.Fatal("a failing pointer check must abort, never fall through to trashing")
	}
	if len(d.trashedIDs()) != 0 {
		t.Fatalf("trashed %v with a broken pointer check", d.trashedIDs())
	}
}

func TestEstimate_Math(t *testing.T) {
	e := EstimateFor(240000, 1000, ContentAll, 5)
	// 1 folder lookup + 240 list pages + per file (files.get + export + trash)
	// = 1 + 240 + 720000 Drive calls, each behind the limiter, at 5/s.
	if e.FindCalls != 1 || e.ListCalls != 240 || e.MetaCalls != 240000 || e.ExportCalls != 240000 || e.TrashCalls != 240000 {
		t.Fatalf("calls = %+v", e)
	}
	if e.DBQueries != 480000 {
		t.Fatalf("DBQueries = %d, want 2 per file = 480000", e.DBQueries)
	}
	wantSec := 720241.0 / 5.0
	if e.Seconds < wantSec-1 || e.Seconds > wantSec+1 {
		t.Fatalf("Seconds = %v, want ≈ %v", e.Seconds, wantSec)
	}
	// The estimate always projects the APPLY cost, also for a dry-run in sample
	// mode (that is what the operator is planning).
	if s := EstimateFor(240000, 1000, ContentSample, 5); s != e {
		t.Fatalf("sample-mode estimate = %+v, want the same apply projection %+v", s, e)
	}
}

// Every Drive call (folder lookup, list, files.get, export, trash) must go
// through the limiter: the call right before it in the shared op log is a wait.
func TestRun_EveryDriveCallIsPrecededByWait(t *testing.T) {
	for _, apply := range []bool{false, true} {
		d := standardDrive()
		cfg := baseConfig(t)
		cfg.Apply = apply
		if !apply {
			cfg.ContentCheck = ContentSample
		}
		cfg.Wait = func(context.Context) error {
			d.mu.Lock()
			d.ops = append(d.ops, "wait")
			d.mu.Unlock()
			return nil
		}
		if _, err := New(d, cfg).Run(context.Background()); err != nil {
			t.Fatalf("apply=%v Run: %v", apply, err)
		}
		drive := 0
		for i, op := range d.ops {
			if op == "wait" {
				continue
			}
			drive++
			if i == 0 || d.ops[i-1] != "wait" {
				t.Fatalf("apply=%v: %s at %d is not preceded by a wait\nops=%v", apply, op, i, d.ops)
			}
		}
		// Each Drive call consumes exactly one limiter slot (no wait is "shared").
		waits := len(d.ops) - drive
		if waits != drive {
			t.Fatalf("apply=%v: %d waits for %d Drive calls", apply, waits, drive)
		}
	}
}
