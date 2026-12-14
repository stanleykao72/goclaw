package nlmcleanup

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func TestLoadExclusions_ReadsOnlyDriveDocIDs(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE nlm_notebooks (tenant_id TEXT, scope_kind TEXT, scope_id TEXT, notebook_id TEXT, drive_doc_id TEXT, display_name TEXT)`,
		`INSERT INTO nlm_notebooks VALUES ('t','user','u1','nb1','doc-1','n')`,
		`INSERT INTO nlm_notebooks VALUES ('t','group','g1','nb2','doc-2','n')`,
		`INSERT INTO nlm_notebooks VALUES ('t','shared','','nb3','','n')`, // empty doc id ignored
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	ex, err := LoadExclusions(context.Background(), db)
	if err != nil {
		t.Fatalf("LoadExclusions: %v", err)
	}
	if len(ex) != 2 {
		t.Fatalf("exclusions = %v, want doc-1 and doc-2 only", ex)
	}
	if _, ok := ex["doc-1"]; !ok {
		t.Fatal("doc-1 missing")
	}
	if _, ok := ex[""]; ok {
		t.Fatal("empty drive_doc_id must not enter the set")
	}
}

func TestLoadExclusions_QueryErrorSurfaces(t *testing.T) {
	db, _ := sql.Open("sqlite", ":memory:")
	defer db.Close()
	if _, err := LoadExclusions(context.Background(), db); err == nil {
		t.Fatal("missing table must be an error — never fall back to an empty exclusion set")
	}
}
