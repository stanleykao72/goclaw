package cmd

import (
	"path/filepath"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/upgrade"
)

func TestResolveCustomMigrationsDir_Precedence(t *testing.T) {
	old := customMigrationsDir
	defer func() { customMigrationsDir = old }()

	customMigrationsDir = ""
	t.Setenv("GOCLAW_CUSTOM_MIGRATIONS_DIR", "")
	if got := filepath.Base(resolveCustomMigrationsDir()); got != "migrations_custom" {
		t.Errorf("default dir base = %q, want migrations_custom", got)
	}
	t.Setenv("GOCLAW_CUSTOM_MIGRATIONS_DIR", "/env/dir")
	if got := resolveCustomMigrationsDir(); got != "/env/dir" {
		t.Errorf("env: got %q", got)
	}
	customMigrationsDir = "/flag/dir"
	if got := resolveCustomMigrationsDir(); got != "/flag/dir" {
		t.Errorf("flag must win over env: got %q", got)
	}
}

func TestSelectedLine_DefaultIsMain(t *testing.T) {
	old := migrateLine
	defer func() { migrateLine = old }()
	for in, want := range map[string]upgrade.Line{"": upgrade.LineMain, "custom": upgrade.LineCustom} {
		migrateLine = in
		got, err := selectedLine()
		if err != nil || got != want {
			t.Errorf("--line %q: got %v, %v", in, got, err)
		}
	}
	migrateLine = "nope"
	if _, err := selectedLine(); err == nil {
		t.Error("unknown line must error")
	}
}

func TestLineDirsAreDistinct(t *testing.T) {
	if lineDir(upgrade.LineMain) == lineDir(upgrade.LineCustom) {
		t.Fatal("the two lines must load different source directories")
	}
}
