// Package nlmcleanup finds and (optionally) moves to the Drive trash the blank
// Google Docs that a failing NotebookLM provisioning loop left behind.
//
// SAFETY MODEL
//   - Dry-run is the default. Nothing is written to Drive or to LogDir unless
//     Config.Apply is true.
//   - The only Drive mutation is "move to trash" (recoverable for 30 days);
//     there is no permanent-delete code path.
//   - A file is trashed only when ALL of these hold: it is a native Google Doc
//     directly inside the configured folder; its title starts with
//     "user-<id8>-" for one of the configured scope id8s; its id is NOT in the
//     exclusion set (every drive_doc_id still referenced by nlm_notebooks); it
//     was never modified after creation; and its exported text is empty.
//     Anything uncertain (no dash, export failed, odd timestamps) is skipped
//     and counted, never trashed.
//   - Trashing is batched and rate-limited; each batch is logged write-ahead
//     (planned ids first, then per-file "trashed" lines) so it can be undone
//     from the Drive trash by id.
//   - Re-running is resumable: trashed files no longer appear in the listing.
package nlmcleanup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const mimeGoogleDoc = "application/vnd.google-apps.document"

// utf8BOM is what Drive's text export prepends; built from a rune so the
// source file stays BOM-free.
var utf8BOM = string(rune(0xFEFF))

// Content-check modes.
const (
	// ContentSample exports at most SamplePerScope candidates per scope — a cheap
	// confirmation for dry-runs. Not allowed with Apply.
	ContentSample = "sample"
	// ContentAll exports every candidate before trashing it. Required by Apply.
	ContentAll = "all"
)

// Skip reasons (keys of Report.Skipped).
const (
	SkipNotGoogleDoc      = "not_google_doc"
	SkipNameNoMatch       = "name_no_match"
	SkipNameNoDash        = "name_no_dash" // exactly "user-<id8>": cannot tell it from a legit doc
	SkipExcluded          = "excluded_by_pointer"
	SkipModified          = "modified_after_create"
	SkipBadTimestamps     = "bad_timestamps"
	SkipContentNonEmpty   = "content_not_empty"
	SkipContentCheckError = "content_check_error"
	SkipTooNew            = "created_after_cutoff"
	SkipReferencedLate    = "referenced_late" // a pointer appeared after the initial snapshot
	SkipTrashedMeanwhile  = "trashed_meanwhile"
	// SkipOldestOfTitle: the service's findDoc adopts an unmarked doc only if it
	// is the OLDEST of its title, so that one (all of them on a timestamp tie) is
	// never touched: the adoption window (doc chosen, pointer and content not
	// yet written) cannot be closed by any check made from outside. findDoc can
	// also reuse a younger doc it created itself (marked in appProperties);
	// those are newer than the service version that marks them, so
	// CreatedBefore must be earlier than that deployment.
	SkipOldestOfTitle = "oldest_of_title"
)

// ErrPointerConflict means a file this tool trashed is referenced by
// nlm_notebooks after all (checked after the run).
var ErrPointerConflict = errors.New("trashed files are referenced by nlm_notebooks")

// Pointers is the live view of nlm_notebooks.drive_doc_id. It is queried again
// per file and after the run because the service can adopt a listed orphan
// (findDoc can take the oldest same-titled doc) while the run is in progress.
type Pointers interface {
	// Referenced reports whether any nlm_notebooks row points at the doc.
	Referenced(ctx context.Context, driveDocID string) (bool, error)
	// All returns every referenced drive_doc_id.
	All(ctx context.Context) (map[string]struct{}, error)
	// UserPointerCount returns the number of user-kind pointers in the database.
	UserPointerCount(ctx context.Context) (int, error)
}

// unmodifiedTolerance: a doc whose modifiedTime is within this of createdTime
// has never been appended to (appends are update-media calls that bump it).
const unmodifiedTolerance = 5 * time.Second

const defaultMaxConsecutiveErrors = 10

// errZeroByteExport marks an export that returned no bytes at all.
var errZeroByteExport = errors.New("export returned 0 bytes (a blank Doc exports at least a BOM)")

// File is the Drive metadata the cleaner needs.
type File struct {
	ID       string
	Name     string
	MimeType string
	Created  time.Time
	Modified time.Time
	Trashed  bool // only meaningful from GetMeta (listings exclude trashed files)
}

// Drive is the narrow Drive surface. FindFolderPath must NOT create folders.
// Trash must only move to trash (never permanently delete).
type Drive interface {
	FindFolderPath(ctx context.Context, path []string) (folderID string, found bool, err error)
	// ListFolder lists non-trashed direct children, one page per call.
	ListFolder(ctx context.Context, folderID, pageToken string) (files []File, next string, err error)
	// GetMeta fetches live metadata (modifiedTime, trashed) for one file.
	GetMeta(ctx context.Context, fileID string) (File, error)
	ExportText(ctx context.Context, fileID string) (string, error)
	Trash(ctx context.Context, fileID string) error
}

// Config drives one run.
type Config struct {
	// FolderPath is [root, tenantSlug, "user"], e.g. goclaw-memory/<tenant>/user.
	FolderPath []string
	// ScopeID8s are the 8-char scope id prefixes whose docs may be trashed.
	ScopeID8s []string
	// Exclude holds every drive_doc_id referenced by nlm_notebooks. Never touched.
	Exclude map[string]struct{}
	// Pointers is the live nlm_notebooks view (required by Apply).
	Pointers Pointers
	// CreatedBefore: only files created strictly before this are candidates.
	// Required by Apply (docs created after the fix deploys may be live).
	CreatedBefore time.Time
	// AllowNoPointerOverlap lets Apply proceed when the listing contains no file
	// referenced by nlm_notebooks (normally a sign of the wrong DB or folder).
	AllowNoPointerOverlap bool
	// Apply false (default) = dry-run.
	Apply bool
	// ContentCheck is ContentSample or ContentAll (Apply requires ContentAll).
	ContentCheck   string
	SamplePerScope int
	// BatchSize is how many trashes per batch log (default 100).
	BatchSize int
	// MaxTrash stops after this many trashes (0 = no cap).
	MaxTrash int
	// MaxConsecutiveErrors aborts after this many export failures in a row
	// (default 10).
	MaxConsecutiveErrors int
	// RPS is the Drive request rate used by the default limiter and the estimate.
	RPS float64
	// PageSize is the list page size assumed by the estimate (default 1000).
	PageSize int
	// LogDir receives batch-NNNNN.jsonl files (Apply only).
	LogDir string
	// Wait blocks until the next Drive request may be sent. Nil → rate limiter
	// from RPS (tests inject a no-op).
	Wait func(context.Context) error
	// Now is the clock used to refuse a CreatedBefore in the future (nil → time.Now).
	Now func() time.Time
}

// Estimate is the projected Drive call budget for the matched files.
type Estimate struct {
	FindCalls   int // folder lookup
	ListCalls   int
	MetaCalls   int // files.get per file (apply)
	ExportCalls int
	TrashCalls  int
	DBQueries   int // nlm_notebooks pointer checks (2 per file); not Drive, not rate-limited
	Seconds     float64
}

// SkipStat describes the docs skipped for one reason.
type SkipStat struct {
	Count   int
	Pointer int // of these, referenced by nlm_notebooks
	First   time.Time
	Last    time.Time
	Shapes  map[string]int
}

// keptClassSamples is how many docs of each kept class the dry-run exports.
const keptClassSamples = 20

// SkipSampleStat is the result of exporting a sample of one kept class: only
// byte-length buckets and blank / not blank, never content.
type SkipSampleStat struct {
	Checked  int
	Blank    int
	NotBlank int
	Errors   int
	Lens     map[string]int
}

// sampleKept exports up to keptClassSamples docs of each kept class (evenly
// spread over the listing) in dry-run only. Failures are counted, never fatal;
// ten consecutive failures stop that class.
func (c *Cleaner) sampleKept(ctx context.Context, kept map[string][]File, rep *Report) {
	for _, reason := range []string{SkipNameNoDash, SkipModified} {
		files := kept[reason]
		if len(files) == 0 {
			continue
		}
		n := keptClassSamples
		if len(files) < n {
			n = len(files)
		}
		st := &SkipSampleStat{Lens: map[string]int{}}
		if rep.SkipSample == nil {
			rep.SkipSample = map[string]*SkipSampleStat{}
		}
		rep.SkipSample[reason] = st
		streak := 0
		for i := 0; i < n; i++ {
			if ctx.Err() != nil || c.cfg.Wait(ctx) != nil {
				return
			}
			f := files[i*len(files)/n]
			st.Checked++
			text, err := c.drive.ExportText(ctx, f.ID)
			if err != nil {
				st.Errors++
				if errors.Is(err, ErrQuotaExhausted) {
					return
				}
				if streak++; streak >= defaultMaxConsecutiveErrors {
					break
				}
				continue
			}
			st.Lens[lenBucket(len(text))]++
			if len(text) == 0 {
				st.Errors++
				if streak++; streak >= defaultMaxConsecutiveErrors {
					break
				}
				continue
			}
			streak = 0
			if isBlank(text) {
				st.Blank++
			} else {
				st.NotBlank++
			}
		}
	}
}

func (r *Report) noteSkip(reason string, f File, referenced bool) {
	if r.SkipDetail == nil {
		r.SkipDetail = map[string]*SkipStat{}
	}
	s := r.SkipDetail[reason]
	if s == nil {
		s = &SkipStat{Shapes: map[string]int{}}
		r.SkipDetail[reason] = s
	}
	s.Count++
	if referenced {
		s.Pointer++
	}
	s.Shapes[NameShape(f.Name)]++
	if !f.Created.IsZero() {
		if s.First.IsZero() || f.Created.Before(s.First) {
			s.First = f.Created
		}
		if f.Created.After(s.Last) {
			s.Last = f.Created
		}
	}
}

// Report is the outcome of a run.
type Report struct {
	Listed  int
	Matched int
	ByScope map[string]int
	ByDay   map[string]int
	Skipped map[string]int
	// SkipDetail breaks each initial skip reason down: created-day range, title
	// shapes (never names) and how many docs are referenced by a pointer.
	SkipDetail map[string]*SkipStat
	// PointerDocsListed counts listed docs referenced by nlm_notebooks whatever
	// their scope (pointer docs of non-target scopes are never candidates).
	PointerDocsListed int
	// UserPointers is the number of user-kind pointers in the database; apply
	// requires PointerDocsListed to equal it.
	UserPointers int
	// SkipSample is the dry-run export sample of the classes the tool keeps
	// (name_no_dash, modified_after_create): informational, never changes their fate.
	SkipSample     map[string]*SkipSampleStat
	SampleChecked  int
	SampleNonEmpty int
	Trashed        int
	Batches        int
	Interrupted    bool
	Estimate       Estimate
	// Conflicts lists trashed ids found in nlm_notebooks by the post-run check.
	Conflicts []string
	// ConflictsFile is the ids file written next to the batch logs when
	// Conflicts is non-empty (feed it to --only-ids-file).
	ConflictsFile string
	// KeptOldest counts candidates kept because they are the oldest doc of
	// their title (see SkipOldestOfTitle).
	KeptOldest int
	// ExportLen is the distribution of exported byte lengths (bucket → count).
	// Only lengths are recorded, never content.
	ExportLen map[string]int
}

// lenBucket maps an exported byte length to a coarse bucket label. "0" and "3"
// are exact on purpose: 0 bytes is not what a blank Doc exports, and 3 is the
// BOM alone.
func lenBucket(n int) string {
	switch {
	case n == 0:
		return "0"
	case n < 3:
		return "1-2"
	case n == 3:
		return "3"
	case n <= 8:
		return "4-8"
	case n <= 64:
		return "9-64"
	default:
		return "65+"
	}
}

func (r *Report) noteLen(n int) {
	if r.ExportLen == nil {
		r.ExportLen = map[string]int{}
	}
	r.ExportLen[lenBucket(n)]++
}

// EstimateFor projects the call budget for n files (all listed and matched).
func EstimateFor(n, pageSize int, mode string, rps float64) Estimate {
	return estimate(n, n, pageSize, mode, rps)
}

func estimate(listed, matched, pageSize int, mode string, rps float64) Estimate {
	if pageSize <= 0 {
		pageSize = 1000
	}
	// Always the APPLY cost (mode is accepted for API compatibility): per file
	// one files.get + one export + one trash, each behind the limiter, plus two
	// pointer queries against the database.
	e := Estimate{
		FindCalls:   1,
		ListCalls:   (listed + pageSize - 1) / pageSize,
		MetaCalls:   matched,
		ExportCalls: matched,
		TrashCalls:  matched,
		DBQueries:   2 * matched,
	}
	if rps > 0 {
		e.Seconds = float64(e.FindCalls+e.ListCalls+e.MetaCalls+e.ExportCalls+e.TrashCalls) / rps
	}
	return e
}

// Cleaner runs the cleanup.
type Cleaner struct {
	drive Drive
	cfg   Config
}

// New builds a Cleaner, filling defaults.
func New(d Drive, cfg Config) *Cleaner {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.ContentCheck == "" {
		cfg.ContentCheck = ContentSample
	}
	if cfg.SamplePerScope <= 0 {
		cfg.SamplePerScope = 20
	}
	if cfg.PageSize <= 0 {
		cfg.PageSize = 1000
	}
	if cfg.Wait == nil {
		cfg.Wait = newLimiter(cfg.RPS)
	}
	return &Cleaner{drive: d, cfg: cfg}
}

type candidate struct {
	File
	scope string
}

// Run lists the folder, classifies every file, then (Apply only) trashes the
// qualifying ones in logged batches. The returned Report is valid even when an
// error is returned.
func (c *Cleaner) Run(ctx context.Context) (Report, error) {
	rep := Report{ByScope: map[string]int{}, ByDay: map[string]int{}, Skipped: map[string]int{}}
	cfg := c.cfg

	if cfg.Apply {
		if cfg.ContentCheck != ContentAll {
			return rep, errors.New("nlmcleanup: apply requires content-check=all")
		}
		if len(cfg.Exclude) == 0 {
			return rep, errors.New("nlmcleanup: apply refused: exclusion list is empty (nlm_notebooks should reference docs)")
		}
		if cfg.Pointers == nil {
			return rep, errors.New("nlmcleanup: apply requires a live pointer checker")
		}
		if cfg.CreatedBefore.IsZero() {
			return rep, errors.New("nlmcleanup: apply requires CreatedBefore (a cutoff before the fixed version was deployed)")
		}
		if cfg.LogDir == "" {
			return rep, errors.New("nlmcleanup: apply requires a LogDir")
		}
		if err := os.MkdirAll(cfg.LogDir, 0o750); err != nil {
			return rep, fmt.Errorf("nlmcleanup: create log dir: %w", err)
		}
	}
	if len(cfg.ScopeID8s) == 0 {
		return rep, errors.New("nlmcleanup: no scope id8s configured")
	}
	now := time.Now
	if cfg.Now != nil {
		now = cfg.Now
	}
	if !cfg.CreatedBefore.IsZero() && cfg.CreatedBefore.After(now()) {
		return rep, fmt.Errorf("nlmcleanup: CreatedBefore %s is in the future; use the time ingest was disabled or earlier",
			cfg.CreatedBefore.UTC().Format(time.RFC3339))
	}

	// Every Drive call goes through the limiter, the folder lookup included.
	if err := cfg.Wait(ctx); err != nil {
		rep.Interrupted = true
		return rep, err
	}
	folderID, found, err := c.drive.FindFolderPath(ctx, cfg.FolderPath)
	if err != nil {
		return rep, fmt.Errorf("find folder %s: %w", strings.Join(cfg.FolderPath, "/"), err)
	}
	if !found {
		return rep, fmt.Errorf("folder %s not found (this tool never creates folders)", strings.Join(cfg.FolderPath, "/"))
	}

	// Phase 1: list everything first (read-only). The oldest doc per title must
	// be known before any file can be classified.
	var listed []File
	token := ""
	for {
		if err := cfg.Wait(ctx); err != nil {
			rep.Interrupted = true
			return rep, err
		}
		files, next, err := c.drive.ListFolder(ctx, folderID, token)
		if err != nil {
			return rep, fmt.Errorf("list folder: %w", err)
		}
		listed = append(listed, files...)
		rep.Listed += len(files)
		if next == "" {
			break
		}
		token = next
	}
	// Classify (read-only).
	var cands []candidate
	oldest := oldestPerTitle(listed)
	kept := map[string][]File{} // classes the dry-run samples (never trashed)
	for _, f := range listed {
		if _, ref := cfg.Exclude[f.ID]; ref {
			rep.PointerDocsListed++
		}
		if cand, reason := c.classify(f, oldest); reason != "" {
			rep.Skipped[reason]++
			_, ref := cfg.Exclude[f.ID]
			rep.noteSkip(reason, f, ref)
			if reason == SkipNameNoDash || reason == SkipModified {
				kept[reason] = append(kept[reason], f)
			}
			if reason == SkipOldestOfTitle {
				rep.KeptOldest++
			}
		} else {
			cands = append(cands, cand)
			rep.Matched++
			rep.ByScope[cand.scope]++
			rep.ByDay[cand.Created.UTC().Format("2006-01-02")]++
		}
	}
	rep.Estimate = estimate(rep.Listed, rep.Matched, cfg.PageSize, cfg.ContentCheck, cfg.RPS)

	if cfg.Pointers != nil {
		n, err := cfg.Pointers.UserPointerCount(ctx)
		if err != nil {
			return rep, fmt.Errorf("count user pointers: %w", err)
		}
		rep.UserPointers = n
	}
	if !cfg.Apply {
		err := c.sample(ctx, cands, &rep)
		if err == nil && cfg.ContentCheck == ContentSample {
			c.sampleKept(ctx, kept, &rep)
		}
		return rep, err
	}
	// Strict gate: every user-kind pointer in the database must show up as a
	// pointer doc in this folder listing, and nothing else may. A mismatch means
	// the wrong database or folder, or a pointer doc that went missing.
	if !cfg.AllowNoPointerOverlap {
		if rep.UserPointers == 0 {
			return rep, errors.New("nlmcleanup: apply refused: the database holds no user-kind pointers " +
				"(wrong database? pass the explicit override only if that is expected)")
		}
		if rep.PointerDocsListed != rep.UserPointers {
			return rep, fmt.Errorf("nlmcleanup: apply refused: pointer docs found in the listing = %d but user-kind pointers in the database = %d "+
				"(wrong database or folder, or a pointer doc is missing; pass the explicit override only if that is expected)",
				rep.PointerDocsListed, rep.UserPointers)
		}
	}
	runErr := c.apply(ctx, cands, &rep)
	if verr := c.verifyNoConflicts(ctx, &rep); verr != nil {
		return rep, errors.Join(runErr, verr)
	}
	return rep, runErr
}

// verifyNoConflicts compares every id in the batch logs (this and earlier runs)
// with the CURRENT nlm_notebooks table.
func (c *Cleaner) verifyNoConflicts(ctx context.Context, rep *Report) error {
	// Detached from ctx: this check must still run after Ctrl-C.
	vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	res, err := VerifyLog(vctx, c.cfg.Pointers, c.cfg.LogDir)
	rep.Conflicts = res.Conflicts
	if len(res.Conflicts) > 0 {
		// Best effort: a file --untrash-from-log --only-ids-file can read as is.
		if p, werr := WriteConflictIDs(c.cfg.LogDir, res.Conflicts); werr == nil {
			rep.ConflictsFile = p
		}
	}
	if err != nil {
		return fmt.Errorf("post-run verification: %w", err)
	}
	return nil
}

// titleAge is the earliest createdTime among the Google Docs of one title.
type titleAge struct {
	earliest time.Time
	unknown  bool // some doc of the title has no usable createdTime
}

// oldestPerTitle computes, over ALL listed Google Docs (not just candidates),
// the earliest createdTime of each exact Name: that is the doc findDoc adopts.
func oldestPerTitle(files []File) map[string]titleAge {
	m := map[string]titleAge{}
	for _, f := range files {
		if f.MimeType != mimeGoogleDoc {
			continue
		}
		a := m[f.Name]
		if f.Created.IsZero() {
			a.unknown = true
		} else if a.earliest.IsZero() || f.Created.Before(a.earliest) {
			a.earliest = f.Created
		}
		m[f.Name] = a
	}
	return m
}

// classify returns the candidate, or a skip reason.
func (c *Cleaner) classify(f File, oldest map[string]titleAge) (candidate, string) {
	if f.MimeType != mimeGoogleDoc {
		return candidate{}, SkipNotGoogleDoc
	}
	scope := ""
	for _, id8 := range c.cfg.ScopeID8s {
		if strings.HasPrefix(f.Name, "user-"+id8+"-") {
			scope = id8
			break
		}
		if f.Name == "user-"+id8 {
			return candidate{}, SkipNameNoDash
		}
	}
	if scope == "" {
		return candidate{}, SkipNameNoMatch
	}
	if _, ok := c.cfg.Exclude[f.ID]; ok {
		return candidate{}, SkipExcluded
	}
	if f.Created.IsZero() || f.Modified.IsZero() {
		return candidate{}, SkipBadTimestamps
	}
	if f.Modified.Sub(f.Created) > unmodifiedTolerance {
		return candidate{}, SkipModified
	}
	if !c.cfg.CreatedBefore.IsZero() && !f.Created.Before(c.cfg.CreatedBefore) {
		return candidate{}, SkipTooNew
	}
	// Keep the oldest doc of the title (all of them on a tie, and every doc of a
	// title whose age cannot be established).
	if a := oldest[f.Name]; a.unknown || !f.Created.After(a.earliest) {
		return candidate{}, SkipOldestOfTitle
	}
	return candidate{File: f, scope: scope}, ""
}

// sample exports up to SamplePerScope candidates per scope (dry-run only) so
// the "blank docs are really blank" assumption is checked without 240k exports.
func (c *Cleaner) sample(ctx context.Context, cands []candidate, rep *Report) error {
	if c.cfg.ContentCheck != ContentSample {
		return nil
	}
	perScope := map[string]int{}
	errStreak := 0
	for _, cand := range cands {
		if perScope[cand.scope] >= c.cfg.SamplePerScope {
			continue
		}
		if ctx.Err() != nil || c.cfg.Wait(ctx) != nil {
			return nil
		}
		perScope[cand.scope]++
		rep.SampleChecked++
		text, err := c.drive.ExportText(ctx, cand.ID)
		if err != nil {
			rep.Skipped[SkipContentCheckError]++
			if abort := c.exportFailure(err, &errStreak); abort != nil {
				return abort
			}
			continue
		}
		rep.noteLen(len(text))
		if len(text) == 0 {
			rep.Skipped[SkipContentCheckError]++
			if abort := c.exportFailure(errZeroByteExport, &errStreak); abort != nil {
				return abort
			}
			continue
		}
		errStreak = 0
		if !isBlank(text) {
			rep.SampleNonEmpty++
		}
	}
	return nil
}

// exportFailure decides whether a failed export must stop the run: a quota
// error always does, and so do MaxConsecutiveErrors failures in a row (a broken
// network or auth would otherwise burn through every remaining candidate).
func (c *Cleaner) exportFailure(err error, streak *int) error {
	if errors.Is(err, ErrQuotaExhausted) {
		return fmt.Errorf("export: %w", err)
	}
	*streak++
	limit := c.cfg.MaxConsecutiveErrors
	if limit <= 0 {
		limit = defaultMaxConsecutiveErrors
	}
	if *streak >= limit {
		return fmt.Errorf("export failed %d times in a row, aborting: %w", *streak, err)
	}
	return nil
}

// isBlank reports whether exported text has no content (BOM and whitespace only).
func isBlank(s string) bool {
	return strings.TrimSpace(strings.ReplaceAll(s, utf8BOM, "")) == ""
}

// logLine carries only ids, the title's id8 prefix and a time: no display
// names (personal data) are written to the log.
type logLine struct {
	ID    string `json:"id"`
	Scope string `json:"scope,omitempty"`
	State string `json:"state"`
	At    string `json:"at"`
}

func nowStamp() string { return time.Now().UTC().Format(time.RFC3339) }

// batchLog is the current batch-NNNNN.jsonl, rotated every BatchSize files.
type batchLog struct {
	c   *Cleaner
	rep *Report
	f   *os.File
	enc *json.Encoder
	n   int // lines' files in the current batch
}

func (b *batchLog) write(l logLine) error {
	// Rotate only before a "planned" line so a file's planned and trashed lines
	// always share one log.
	if b.f == nil || (l.State == "planned" && b.n >= b.c.cfg.BatchSize) {
		if err := b.close(); err != nil {
			return err
		}
		path := filepath.Join(b.c.cfg.LogDir, fmt.Sprintf("batch-%05d.jsonl", b.c.nextBatchNumber(b.rep)))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
		if err != nil {
			return fmt.Errorf("open batch log: %w", err)
		}
		b.f, b.enc, b.n = f, json.NewEncoder(f), 0
		b.rep.Batches++
	}
	if l.State == "planned" {
		b.n++
	}
	if err := b.enc.Encode(l); err != nil {
		return fmt.Errorf("write batch log: %w", err)
	}
	return b.f.Sync()
}

func (b *batchLog) close() error {
	if b.f == nil {
		return nil
	}
	err := b.f.Close()
	b.f, b.enc = nil, nil
	return err
}

// apply handles ONE file at a time, back to back: re-check the pointer table and
// live metadata, export, re-check the pointer table, log "planned", trash, log
// "trashed". Nothing is decided from state older than the previous few calls
// because the service may adopt a listed orphan at any moment.
func (c *Cleaner) apply(ctx context.Context, cands []candidate, rep *Report) (err error) {
	cfg := c.cfg
	log := &batchLog{c: c, rep: rep}
	defer func() {
		if cerr := log.close(); err == nil {
			err = cerr
		}
	}()
	errStreak := 0
	// fail records a per-file check failure; the returned error is non-nil when
	// the run must stop.
	fail := func(e error) error {
		rep.Skipped[SkipContentCheckError]++
		return c.exportFailure(e, &errStreak)
	}

	for _, cand := range cands {
		if ctx.Err() != nil {
			rep.Interrupted = true
			return nil
		}
		if cfg.MaxTrash > 0 && rep.Trashed >= cfg.MaxTrash {
			break
		}
		if werr := cfg.Wait(ctx); werr != nil {
			rep.Interrupted = true
			return nil
		}

		ref, perr := cfg.Pointers.Referenced(ctx, cand.ID)
		if perr != nil {
			if ctx.Err() != nil {
				rep.Interrupted = true
				return nil
			}
			return fmt.Errorf("pointer check for %s: %w", cand.ID, perr)
		}
		if ref {
			rep.Skipped[SkipReferencedLate]++
			continue
		}
		meta, merr := c.drive.GetMeta(ctx, cand.ID)
		if merr != nil {
			if ctx.Err() != nil {
				rep.Interrupted = true
				return nil
			}
			if abort := fail(merr); abort != nil {
				return abort
			}
			continue
		}
		if meta.Trashed {
			rep.Skipped[SkipTrashedMeanwhile]++
			continue
		}
		if meta.Modified.IsZero() || meta.Modified.Sub(cand.Created) > unmodifiedTolerance {
			rep.Skipped[SkipModified]++
			continue
		}

		if werr := cfg.Wait(ctx); werr != nil { // one limiter slot per Drive call
			rep.Interrupted = true
			return nil
		}
		text, eerr := c.drive.ExportText(ctx, cand.ID)
		if eerr != nil {
			if ctx.Err() != nil {
				rep.Interrupted = true
				return nil
			}
			if abort := fail(eerr); abort != nil {
				return abort
			}
			continue
		}
		rep.noteLen(len(text))
		if len(text) == 0 {
			// A blank Doc exports at least a BOM; 0 bytes means something else
			// (truncated or empty response) and is never treated as blank.
			if abort := fail(errZeroByteExport); abort != nil {
				return abort
			}
			continue
		}
		errStreak = 0
		if !isBlank(text) {
			rep.Skipped[SkipContentNonEmpty]++
			continue
		}

		// Take the limiter slot BEFORE the last pointer check so nothing waits
		// between that check and the PATCH.
		if werr := cfg.Wait(ctx); werr != nil {
			rep.Interrupted = true
			return nil
		}
		ref, perr = cfg.Pointers.Referenced(ctx, cand.ID)
		if perr != nil {
			if ctx.Err() != nil {
				rep.Interrupted = true
				return nil
			}
			return fmt.Errorf("pointer check for %s: %w", cand.ID, perr)
		}
		if ref {
			rep.Skipped[SkipReferencedLate]++
			continue
		}
		// Write-ahead: a planned line without a trashed line was NOT trashed
		// (or its Trash call did not return); either way Drive's trash is the
		// source of truth for undo.
		if lerr := log.write(logLine{ID: cand.ID, Scope: cand.scope, State: "planned", At: nowStamp()}); lerr != nil {
			return lerr
		}
		if terr := c.drive.Trash(ctx, cand.ID); terr != nil {
			return fmt.Errorf("trash %s: %w", cand.ID, terr) // wraps ErrQuotaExhausted when applicable
		}
		rep.Trashed++
		if lerr := log.write(logLine{ID: cand.ID, Scope: cand.scope, State: "trashed", At: nowStamp()}); lerr != nil {
			return lerr
		}
	}
	return nil
}

// nextBatchNumber picks the next unused batch-NNNNN number in LogDir so a
// resumed run never overwrites an earlier run's log.
func (c *Cleaner) nextBatchNumber(rep *Report) int {
	n := rep.Batches
	for {
		p := filepath.Join(c.cfg.LogDir, fmt.Sprintf("batch-%05d.jsonl", n))
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return n
		}
		n++
	}
}
