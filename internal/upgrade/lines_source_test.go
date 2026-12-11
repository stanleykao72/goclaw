package upgrade

import (
	"os"
	"path/filepath"
	"testing"
)

// Fix round item 5: both lines must open their migration directory through an
// iofs source over os.DirFS (as upstream does since cab639d1), not a file://
// URL, whose parsing breaks on Windows drive letters and on '#' / '%'.
func TestOpenSource_UsesDirectoryNotURL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mig#rations 100%")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"000001_a.up.sql", "000001_a.down.sql"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("SELECT 1;"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src, err := OpenSource(dir)
	if err != nil {
		t.Fatalf("OpenSource: %v", err)
	}
	defer src.Close()
	first, err := src.First()
	if err != nil || first != 1 {
		t.Fatalf("First() = %d, %v; want version 1", first, err)
	}
}

func TestOpenSource_RealLines(t *testing.T) {
	for name, dir := range map[string]string{"main": mainDirForTest, "custom": customDirForTest} {
		src, err := OpenSource(dir)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := src.First(); err != nil {
			t.Fatalf("%s: First: %v", name, err)
		}
		src.Close()
	}
}
