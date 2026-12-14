package nlmcleanup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// VerifyResult is the outcome of comparing batch-log ids with nlm_notebooks.
type VerifyResult struct {
	Scanned   int      // distinct ids found in the batch logs (planned or trashed)
	Conflicts []string // those currently referenced by nlm_notebooks (sorted)
}

// VerifyLog compares every id in the batch logs of dir with the CURRENT
// nlm_notebooks table. It takes only a Pointers, so it cannot reach Drive.
// ids this tool later restored (restore logs) are not conflicts. A non-empty
// intersection returns ErrPointerConflict (with the ids in the message); an
// unreadable log or a failing query is an error, never a clean pass.
func VerifyLog(ctx context.Context, p Pointers, dir string) (VerifyResult, error) {
	var res VerifyResult
	if strings.TrimSpace(dir) == "" {
		return res, errors.New("nlmcleanup: verify requires the batch log directory")
	}
	ids, err := readLoggedIDs(dir)
	if err != nil {
		return res, fmt.Errorf("nlmcleanup: read batch logs: %w", err)
	}
	restored, err := readRestoredIDs(dir)
	if err != nil {
		return res, fmt.Errorf("nlmcleanup: read restore logs: %w", err)
	}
	all, err := p.All(ctx)
	if err != nil {
		return res, fmt.Errorf("nlmcleanup: read nlm_notebooks: %w", err)
	}
	res.Scanned = len(ids)
	for id := range ids {
		if _, ok := restored[id]; ok {
			continue
		}
		if _, ok := all[id]; ok {
			res.Conflicts = append(res.Conflicts, id)
		}
	}
	sort.Strings(res.Conflicts)
	if len(res.Conflicts) > 0 {
		return res, fmt.Errorf("%w: %s", ErrPointerConflict, strings.Join(res.Conflicts, ","))
	}
	return res, nil
}

// WriteConflictIDs writes the conflicting ids, one per line, to a new
// conflicts-<UTC time>[-N].txt file in dir (never overwriting) and returns its
// path. The file can be fed to --only-ids-file as is.
func WriteConflictIDs(dir string, ids []string) (string, error) {
	if len(ids) == 0 {
		return "", errors.New("nlmcleanup: no conflict ids to write")
	}
	for _, id := range ids {
		if !validFileID.MatchString(id) {
			return "", fmt.Errorf("nlmcleanup: refusing to write invalid id %q", id)
		}
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	var body strings.Builder
	body.WriteString("# ids referenced by nlm_notebooks although this tool trashed them; feed to --only-ids-file\n")
	for _, id := range ids {
		body.WriteString(id + "\n")
	}
	for n := 0; ; n++ {
		name := "conflicts-" + stamp + ".txt"
		if n > 0 {
			name = fmt.Sprintf("conflicts-%s-%d.txt", stamp, n)
		}
		p := filepath.Join(dir, name)
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("nlmcleanup: create conflicts file: %w", err)
		}
		_, werr := f.WriteString(body.String())
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return "", fmt.Errorf("nlmcleanup: write conflicts file: %w", werr)
		}
		return p, nil
	}
}

// readLoggedIDs returns every id named by a planned or trashed line in the
// batch logs of dir (strict format; at least one batch log must exist).
func readLoggedIDs(dir string) (map[string]struct{}, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	ids := map[string]struct{}{}
	files := 0
	for _, e := range entries {
		if e.IsDir() || !batchLogName.MatchString(e.Name()) {
			continue
		}
		files++
		lines, perr := parseLogFile(filepath.Join(dir, e.Name()), "planned", "trashed")
		if perr != nil {
			return nil, perr
		}
		for _, l := range lines {
			ids[l.ID] = struct{}{}
		}
	}
	if files == 0 {
		return nil, fmt.Errorf("no batch-NNNNN.jsonl logs in %s", dir)
	}
	return ids, nil
}
