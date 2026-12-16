package nlmcleanup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// SAFETY MODEL (restore)
//   - The only Drive mutation is PATCH {"trashed":false}.
//   - Only ids named in this tool's own batch-NNNNN.jsonl logs are ever acted
//     on. An id with a "trashed" line is restored; one with only a "planned"
//     line is restored only if Drive reports it as trashed (metadata read
//     first). Any other file name, unknown JSON field, unknown
//     state, missing timestamp or odd id makes the whole run fail before any
//     Drive call.
//   - Dry-run by default; Apply is explicit. Every call goes through the same
//     limiter. A restore log (restore-NNNNN.jsonl, write-ahead) makes the run
//     resumable and auditable.

// batchLogName / restoreLogName are the only file names this tool reads.
var (
	batchLogName   = regexp.MustCompile(`^batch-\d{5,}\.jsonl$`)
	restoreLogName = regexp.MustCompile(`^restore-\d{5,}\.jsonl$`)
)

// ErrRestoreInterrupted means the run stopped before every id was handled.
var ErrRestoreInterrupted = errors.New("restore interrupted before every id was handled")

// validFileID is the whitelist for a Drive file id read from a log or an ids
// file: letters, digits, '_' and '-' only (anything else is not an id this tool
// ever wrote, and must never reach a URL path).
var validFileID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ReadIDsFile reads an ids file: one id per line; blank lines and lines
// starting with '#' are ignored; every id must match the whitelist. An empty
// list is an error (it would be easy to mistake for "restore everything").
func ReadIDsFile(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ids file: %w", err)
	}
	var ids []string
	for i, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if !validFileID.MatchString(s) {
			return nil, fmt.Errorf("ids file line %d: invalid file id", i+1)
		}
		ids = append(ids, s)
	}
	if len(ids) == 0 {
		return nil, errors.New("ids file contains no ids")
	}
	return ids, nil
}

// Restorer is the narrow Drive surface for restoring: read one file's metadata
// and move it out of the trash.
type Restorer interface {
	GetMeta(ctx context.Context, fileID string) (File, error)
	Untrash(ctx context.Context, fileID string) error
}

// UntrashConfig drives one restore run.
type UntrashConfig struct {
	// LogDir holds the batch logs to read and receives restore-NNNNN.jsonl.
	LogDir string
	// Apply false (default) = dry-run: nothing is sent to Drive or written.
	Apply bool
	// OnlyIDs, when non-nil, restricts the run to ids that are in this set AND
	// have a trashed line in the batch logs. Listed ids the logs do not know are
	// never touched (counted in NotInLog).
	OnlyIDs map[string]struct{}
	// MaxConsecutiveErrors aborts after this many failed restores in a row (default 10).
	MaxConsecutiveErrors int
	// Wait blocks until the next Drive request may be sent (nil → default limiter).
	Wait func(context.Context) error
	// RPS feeds the default limiter.
	RPS float64
}

// UntrashReport is the outcome of a restore run.
type UntrashReport struct {
	Candidates      int // ids with a trashed line in the batch logs
	PlannedOnly     int // ids with only a planned line: restored only if Drive says they are trashed
	NotTrashed      int // planned-only ids found outside the trash: nothing to do
	NotInLog        int // ids from the --only-ids-file list that no batch log names: NOT touched
	AlreadyRestored int // skipped: a restore log already records them as restored
	Restored        int
	Failed          int
	Interrupted     bool
}

// parseLogFile strictly parses one of this tool's log files. allowed lists the
// states the file may contain.
func parseLogFile(path string, allowed ...string) ([]logLine, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []logLine
	for i, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader([]byte(line)))
		dec.DisallowUnknownFields()
		var l logLine
		if err := dec.Decode(&l); err != nil {
			return nil, fmt.Errorf("%s line %d: not this tool's log format: %w", filepath.Base(path), i+1, err)
		}
		if dec.More() {
			return nil, fmt.Errorf("%s line %d: trailing data", filepath.Base(path), i+1)
		}
		if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
			return nil, fmt.Errorf("%s line %d: trailing data", filepath.Base(path), i+1)
		}
		okState := false
		for _, s := range allowed {
			if l.State == s {
				okState = true
			}
		}
		if !okState {
			return nil, fmt.Errorf("%s line %d: unexpected state %q", filepath.Base(path), i+1, l.State)
		}
		if !validFileID.MatchString(l.ID) {
			return nil, fmt.Errorf("%s line %d: invalid file id", filepath.Base(path), i+1)
		}
		if _, err := time.Parse(time.RFC3339, l.At); err != nil {
			return nil, fmt.Errorf("%s line %d: bad timestamp", filepath.Base(path), i+1)
		}
		out = append(out, l)
	}
	return out, nil
}

// readTrashedIDs returns the ids with a "trashed" line (sorted, deduplicated)
// and the ids that only have a "planned" line, across all batch logs in dir.
func readTrashedIDs(dir string) (trashed, plannedOnly []string, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("read log dir: %w", err)
	}
	tr, pl := map[string]struct{}{}, map[string]struct{}{}
	files := 0
	for _, e := range entries {
		if e.IsDir() || !batchLogName.MatchString(e.Name()) {
			continue
		}
		files++
		lines, perr := parseLogFile(filepath.Join(dir, e.Name()), "planned", "trashed")
		if perr != nil {
			return nil, nil, perr
		}
		for _, l := range lines {
			if l.State == "trashed" {
				tr[l.ID] = struct{}{}
			} else {
				pl[l.ID] = struct{}{}
			}
		}
	}
	if files == 0 {
		return nil, nil, fmt.Errorf("no batch-NNNNN.jsonl logs in %s", dir)
	}
	for id := range tr {
		trashed = append(trashed, id)
	}
	for id := range pl {
		if _, ok := tr[id]; !ok {
			plannedOnly = append(plannedOnly, id)
		}
	}
	sort.Strings(trashed)
	sort.Strings(plannedOnly)
	return trashed, plannedOnly, nil
}

// readRestoredIDs returns ids already marked "restored" by earlier restore logs.
func readRestoredIDs(dir string) (map[string]struct{}, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	done := map[string]struct{}{}
	for _, e := range entries {
		if e.IsDir() || !restoreLogName.MatchString(e.Name()) {
			continue
		}
		lines, perr := parseLogFile(filepath.Join(dir, e.Name()), "planned", "restored")
		if perr != nil {
			return nil, perr
		}
		for _, l := range lines {
			if l.State == "restored" {
				done[l.ID] = struct{}{}
			}
		}
	}
	return done, nil
}

func nextRestoreLogPath(dir string) string {
	for n := 0; ; n++ {
		p := filepath.Join(dir, fmt.Sprintf("restore-%05d.jsonl", n))
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return p
		}
	}
}

// Untrash restores the files this tool trashed (per its batch logs). The
// returned report is valid even when an error is returned.
func Untrash(ctx context.Context, d Restorer, cfg UntrashConfig) (rep UntrashReport, err error) {
	if strings.TrimSpace(cfg.LogDir) == "" {
		return rep, errors.New("nlmcleanup: untrash requires the batch log directory")
	}
	ids, plannedOnly, err := readTrashedIDs(cfg.LogDir)
	if err != nil {
		return rep, fmt.Errorf("nlmcleanup: %w", err)
	}
	if cfg.OnlyIDs != nil {
		inLog := make(map[string]struct{}, len(ids)+len(plannedOnly))
		pick := func(all []string) (picked []string) {
			for _, id := range all {
				inLog[id] = struct{}{}
				if _, ok := cfg.OnlyIDs[id]; ok {
					picked = append(picked, id)
				}
			}
			return picked
		}
		ids, plannedOnly = pick(ids), pick(plannedOnly)
		for id := range cfg.OnlyIDs {
			if _, ok := inLog[id]; !ok {
				rep.NotInLog++
			}
		}
	}
	rep.Candidates = len(ids)
	rep.PlannedOnly = len(plannedOnly)
	if !cfg.Apply {
		return rep, nil
	}
	done, err := readRestoredIDs(cfg.LogDir)
	if err != nil {
		return rep, fmt.Errorf("nlmcleanup: read restore logs: %w", err)
	}
	wait := cfg.Wait
	if wait == nil {
		wait = newLimiter(cfg.RPS)
	}
	limit := cfg.MaxConsecutiveErrors
	if limit <= 0 {
		limit = defaultMaxConsecutiveErrors
	}

	var f *os.File
	var enc *json.Encoder
	write := func(l logLine) error {
		if f == nil {
			nf, oerr := os.OpenFile(nextRestoreLogPath(cfg.LogDir), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
			if oerr != nil {
				return fmt.Errorf("open restore log: %w", oerr)
			}
			f, enc = nf, json.NewEncoder(nf)
		}
		if eerr := enc.Encode(l); eerr != nil {
			return fmt.Errorf("write restore log: %w", eerr)
		}
		return f.Sync()
	}
	defer func() {
		if f != nil {
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
	}()

	interrupted := func() (UntrashReport, error) {
		rep.Interrupted = true
		return rep, ErrRestoreInterrupted
	}
	streak := 0
	certain := len(ids)
	for i, id := range append(ids, plannedOnly...) {
		plannedOnlyID := i >= certain
		if _, ok := done[id]; ok {
			rep.AlreadyRestored++
			continue
		}
		if ctx.Err() != nil {
			return interrupted()
		}
		if werr := wait(ctx); werr != nil {
			return interrupted()
		}
		var uerr error
		if plannedOnlyID {
			// The log cannot say whether the trash call was made; Drive can.
			meta, merr := d.GetMeta(ctx, id)
			if merr == nil && !meta.Trashed {
				streak = 0
				rep.NotTrashed++
				continue
			}
			uerr = merr
			if uerr == nil && wait(ctx) != nil {
				return interrupted()
			}
		}
		if uerr == nil {
			if lerr := write(logLine{ID: id, State: "planned", At: nowStamp()}); lerr != nil {
				return rep, lerr
			}
			uerr = d.Untrash(ctx, id)
		}
		if uerr != nil {
			if ctx.Err() != nil {
				return interrupted()
			}
			rep.Failed++
			if errors.Is(uerr, ErrQuotaExhausted) {
				return rep, fmt.Errorf("untrash %s: %w", id, uerr)
			}
			streak++
			if streak >= limit {
				return rep, fmt.Errorf("untrash failed %d times in a row, aborting: %w", streak, uerr)
			}
			continue
		}
		streak = 0
		rep.Restored++
		if lerr := write(logLine{ID: id, State: "restored", At: nowStamp()}); lerr != nil {
			return rep, lerr
		}
	}
	if rep.Failed > 0 {
		return rep, fmt.Errorf("%d ids could not be restored: run again, or restore them from the Drive trash by hand", rep.Failed)
	}
	return rep, nil
}
