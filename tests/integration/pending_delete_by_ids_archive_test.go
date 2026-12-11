//go:build integration

package integration

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// Task 3.7 (spec gateway-upstream-sync): the group-memory curation trim goes
// through DeleteByIDs; every row it removes must first land in the archive
// (upstream archive-before-delete contract), with the same reason the other
// "buffer handed over" path uses.
func TestPGDeleteByIDsArchivesBeforeDelete(t *testing.T) {
	historyKey := "group-" + uuid.NewString()
	s, ctx, msgs := seedPendingGroup(t, historyKey, 5)

	trim := []uuid.UUID{msgs[0].ID, msgs[1].ID, msgs[2].ID}
	if err := s.DeleteByIDs(ctx, trim); err != nil {
		t.Fatalf("DeleteByIDs: %v", err)
	}

	live, err := s.ListByKey(ctx, "dangzalo", historyKey)
	if err != nil {
		t.Fatalf("ListByKey: %v", err)
	}
	if len(live) != 2 {
		t.Fatalf("live rows = %d, want the 2 untouched messages", len(live))
	}

	archived, err := s.ListArchivedByKey(ctx, "dangzalo", historyKey, time.Time{}, 0)
	if err != nil {
		t.Fatalf("ListArchivedByKey: %v", err)
	}
	if len(archived) != len(trim) {
		t.Fatalf("archived %d rows, want exactly the %d trimmed ones", len(archived), len(trim))
	}
	byBody := map[string]string{}
	for _, a := range archived {
		byBody[a.Body] = a.ArchiveReason
	}
	for _, m := range msgs[:3] {
		reason, ok := byBody[m.Body]
		if !ok {
			t.Fatalf("trimmed message %q missing from archive (lost on delete)", m.Body)
		}
		if reason != store.ArchiveReasonConsumed {
			t.Fatalf("archive reason = %q, want %q", reason, store.ArchiveReasonConsumed)
		}
	}
	for _, m := range msgs[3:] {
		if _, ok := byBody[m.Body]; ok {
			t.Fatalf("untouched message %q was archived", m.Body)
		}
	}
}

// Task 4.2 (design D8, R1): the memory_chunks.tsv generation expression and
// every memory_search query must use the same text-search configuration
// ('russian'). A mismatch silently breaks stemming-based recall.
func TestMemoryChunksTSVAndMemorySearchUseSameConfig(t *testing.T) {
	db := testDB(t)

	var genExpr string
	err := db.QueryRow(`
		SELECT pg_get_expr(d.adbin, d.adrelid)
		FROM pg_attrdef d
		JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
		WHERE d.adrelid = 'memory_chunks'::regclass AND a.attname = 'tsv'`).Scan(&genExpr)
	if err != nil {
		t.Fatalf("read memory_chunks.tsv generation expression: %v", err)
	}
	cfgRe := regexp.MustCompile(`'([a-z_]+)'::regconfig`)
	m := cfgRe.FindStringSubmatch(genExpr)
	if m == nil {
		t.Fatalf("no regconfig in tsv generation expression: %s", genExpr)
	}
	generated := m[1]

	src, err := os.ReadFile("../../internal/store/pg/memory_search.go")
	if err != nil {
		t.Fatalf("read memory_search.go: %v", err)
	}
	queryRe := regexp.MustCompile(`plainto_tsquery\('([a-z_]+)'`)
	hits := queryRe.FindAllStringSubmatch(string(src), -1)
	if len(hits) == 0 {
		t.Fatal("memory_search.go has no plainto_tsquery call; the check would be vacuous")
	}
	for _, h := range hits {
		if h[1] != generated {
			t.Fatalf("memory_search query uses %q but memory_chunks.tsv is generated with %q (%s)",
				h[1], generated, strings.TrimSpace(genExpr))
		}
	}
	if generated != "russian" {
		t.Fatalf("memory_chunks.tsv config = %q, design D8 (R1) expects russian", generated)
	}
}
