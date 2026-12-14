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
}

func (d *fakeDrive) FindFolderPath(ctx context.Context, path []string) (string, bool, error) {
	return "folder-1", d.folderFound, nil
}

func (d *fakeDrive) ListFolder(ctx context.Context, folderID, pageToken string) ([]File, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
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
	// Write-ahead: every planned line precedes the first trashed line.
	lines := strings.Split(strings.TrimSpace(string(b1)), "\n")
	seenTrashed := false
	for _, l := range lines {
		if strings.Contains(l, `"state":"trashed"`) {
			seenTrashed = true
		}
		if strings.Contains(l, `"state":"planned"`) && seenTrashed {
			t.Fatalf("planned line after a trashed line (not write-ahead):\n%s", b1)
		}
	}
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

func TestEstimate_Math(t *testing.T) {
	e := EstimateFor(240000, 1000, ContentAll, 5)
	// 240 list pages + 240000 exports + 240000 trashes = 480240 calls at 5/s.
	if e.ListCalls != 240 || e.ExportCalls != 240000 || e.TrashCalls != 240000 {
		t.Fatalf("calls = %+v", e)
	}
	wantSec := 480240.0 / 5.0
	if e.Seconds < wantSec-1 || e.Seconds > wantSec+1 {
		t.Fatalf("Seconds = %v, want ≈ %v", e.Seconds, wantSec)
	}
}
