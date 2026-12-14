package nlmcleanup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// VerifyLog compares the ids in the batch logs with the CURRENT pointer table.
// It takes only a Pointers: it cannot reach Drive.
func TestVerifyLog_ReportsOverlapOnly(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "planned"), logL("a1", "trashed"), logL("a2", "planned"), logL("a2", "trashed"))
	writeLog(t, dir, "batch-00001.jsonl", logL("c1", "planned")) // planned-only ids are checked too

	clean, err := VerifyLog(context.Background(), newFakePointers("unrelated"), dir)
	if err != nil || len(clean.Conflicts) != 0 || clean.Scanned != 3 {
		t.Fatalf("clean = %+v err=%v, want 3 scanned and no conflicts", clean, err)
	}

	res, err := VerifyLog(context.Background(), newFakePointers("a2", "c1", "unrelated"), dir)
	if !errors.Is(err, ErrPointerConflict) {
		t.Fatalf("err = %v, want ErrPointerConflict", err)
	}
	if strings.Join(res.Conflicts, ",") != "a2,c1" || !strings.Contains(err.Error(), "a2,c1") {
		t.Fatalf("conflicts = %v err = %v, want a2,c1 listed", res.Conflicts, err)
	}
}

// A restored id is out of the trash again, so a pointer to it is not a conflict.
func TestVerifyLog_IgnoresRestoredIDs(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "trashed"), logL("a2", "trashed"))
	writeLog(t, dir, "restore-00000.jsonl", logL("a2", "planned"), logL("a2", "restored"))
	res, err := VerifyLog(context.Background(), newFakePointers("a1", "a2"), dir)
	if !errors.Is(err, ErrPointerConflict) || strings.Join(res.Conflicts, ",") != "a1" {
		t.Fatalf("res = %+v err = %v, want only a1 (a2 was restored)", res, err)
	}
}

func TestVerifyLog_Errors(t *testing.T) {
	if _, err := VerifyLog(context.Background(), newFakePointers(), t.TempDir()); err == nil {
		t.Error("a directory without batch logs must be an error, not a clean pass")
	}
	if _, err := VerifyLog(context.Background(), newFakePointers(), ""); err == nil {
		t.Error("empty dir must be an error")
	}
	dir := t.TempDir()
	writeLog(t, dir, "batch-00000.jsonl", logL("a1", "trashed"))
	p := newFakePointers()
	p.err = errors.New("db down")
	if _, err := VerifyLog(context.Background(), p, dir); err == nil || errors.Is(err, ErrPointerConflict) {
		t.Errorf("a failing database query must be an error (not a pass, not a conflict): %v", err)
	}
	// A line that is not this tool's format fails the whole verification.
	if err := os.WriteFile(filepath.Join(dir, "batch-00001.jsonl"), []byte("not json\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyLog(context.Background(), newFakePointers(), dir); err == nil {
		t.Error("an unreadable batch log must fail the verification")
	}
}
