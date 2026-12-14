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
)

// unmodifiedTolerance: a doc whose modifiedTime is within this of createdTime
// has never been appended to (appends are update-media calls that bump it).
const unmodifiedTolerance = 5 * time.Second

const defaultMaxConsecutiveErrors = 10

// File is the Drive metadata the cleaner needs.
type File struct {
	ID       string
	Name     string
	MimeType string
	Created  time.Time
	Modified time.Time
}

// Drive is the narrow Drive surface. FindFolderPath must NOT create folders.
// Trash must only move to trash (never permanently delete).
type Drive interface {
	FindFolderPath(ctx context.Context, path []string) (folderID string, found bool, err error)
	// ListFolder lists non-trashed direct children, one page per call.
	ListFolder(ctx context.Context, folderID, pageToken string) (files []File, next string, err error)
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
}

// Estimate is the projected Drive call budget for the matched files.
type Estimate struct {
	ListCalls   int
	ExportCalls int
	TrashCalls  int
	Seconds     float64
}

// Report is the outcome of a run.
type Report struct {
	Listed         int
	Matched        int
	ByScope        map[string]int
	ByDay          map[string]int
	Skipped        map[string]int
	SampleChecked  int
	SampleNonEmpty int
	Trashed        int
	Batches        int
	Interrupted    bool
	Estimate       Estimate
}

// EstimateFor projects the call budget for n files (all listed and matched).
func EstimateFor(n, pageSize int, mode string, rps float64) Estimate {
	return estimate(n, n, pageSize, mode, rps)
}

func estimate(listed, matched, pageSize int, mode string, rps float64) Estimate {
	if pageSize <= 0 {
		pageSize = 1000
	}
	e := Estimate{
		ListCalls:  (listed + pageSize - 1) / pageSize,
		TrashCalls: matched,
	}
	if mode == ContentAll {
		e.ExportCalls = matched
	}
	if rps > 0 {
		e.Seconds = float64(e.ListCalls+e.ExportCalls+e.TrashCalls) / rps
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

	folderID, found, err := c.drive.FindFolderPath(ctx, cfg.FolderPath)
	if err != nil {
		return rep, fmt.Errorf("find folder %s: %w", strings.Join(cfg.FolderPath, "/"), err)
	}
	if !found {
		return rep, fmt.Errorf("folder %s not found (this tool never creates folders)", strings.Join(cfg.FolderPath, "/"))
	}

	// Phase 1: list + classify (read-only).
	var cands []candidate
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
		for _, f := range files {
			rep.Listed++
			if cand, reason := c.classify(f); reason != "" {
				rep.Skipped[reason]++
			} else {
				cands = append(cands, cand)
				rep.Matched++
				rep.ByScope[cand.scope]++
				rep.ByDay[cand.Created.UTC().Format("2006-01-02")]++
			}
		}
		if next == "" {
			break
		}
		token = next
	}
	rep.Estimate = estimate(rep.Listed, rep.Matched, cfg.PageSize, cfg.ContentCheck, cfg.RPS)

	if !cfg.Apply {
		return rep, c.sample(ctx, cands, &rep)
	}
	return rep, c.apply(ctx, cands, &rep)
}

// classify returns the candidate, or a skip reason.
func (c *Cleaner) classify(f File) (candidate, string) {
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

type logLine struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Created string `json:"created,omitempty"`
	State   string `json:"state"`
}

func (c *Cleaner) apply(ctx context.Context, cands []candidate, rep *Report) error {
	cfg := c.cfg
	var batch []candidate
	errStreak := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := c.trashBatch(ctx, batch, rep)
		batch = nil
		return err
	}

	for _, cand := range cands {
		if ctx.Err() != nil {
			rep.Interrupted = true
			return nil
		}
		if cfg.MaxTrash > 0 && rep.Trashed+len(batch) >= cfg.MaxTrash {
			break
		}
		if err := cfg.Wait(ctx); err != nil {
			rep.Interrupted = true
			return nil
		}
		text, err := c.drive.ExportText(ctx, cand.ID)
		if err != nil {
			if ctx.Err() != nil {
				rep.Interrupted = true
				return nil
			}
			rep.Skipped[SkipContentCheckError]++
			if abort := c.exportFailure(err, &errStreak); abort != nil {
				if ferr := flush(); ferr != nil {
					return ferr
				}
				return abort
			}
			continue
		}
		errStreak = 0
		if !isBlank(text) {
			rep.Skipped[SkipContentNonEmpty]++
			continue
		}
		batch = append(batch, cand)
		if len(batch) >= cfg.BatchSize {
			if err := flush(); err != nil {
				return err
			}
			if rep.Interrupted {
				return nil
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	return nil
}

// trashBatch writes the planned ids, then trashes one by one, logging each
// success. A mid-batch interrupt leaves a log whose planned ids without a
// trashed line were NOT trashed.
func (c *Cleaner) trashBatch(ctx context.Context, batch []candidate, rep *Report) error {
	rep.Batches++
	path := filepath.Join(c.cfg.LogDir, fmt.Sprintf("batch-%05d.jsonl", c.nextBatchNumber(rep)))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("open batch log: %w", err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)

	for _, cand := range batch {
		if err := enc.Encode(logLine{ID: cand.ID, Name: cand.Name, Created: cand.Created.UTC().Format(time.RFC3339), State: "planned"}); err != nil {
			return fmt.Errorf("write batch log: %w", err)
		}
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync batch log: %w", err)
	}

	for _, cand := range batch {
		if ctx.Err() != nil {
			rep.Interrupted = true
			return nil
		}
		if err := c.cfg.Wait(ctx); err != nil {
			rep.Interrupted = true
			return nil
		}
		if err := c.drive.Trash(ctx, cand.ID); err != nil {
			return fmt.Errorf("trash %s: %w", cand.ID, err)
		}
		rep.Trashed++
		if err := enc.Encode(logLine{ID: cand.ID, State: "trashed"}); err != nil {
			return fmt.Errorf("write batch log: %w", err)
		}
		_ = f.Sync()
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
