package cmd

import (
	"strings"
	"testing"
)

func TestNLMCleanupOpts_Validate(t *testing.T) {
	ok := func() *nlmCleanupOpts {
		return &nlmCleanupOpts{TenantSlug: "esmith", ScopeID8s: []string{"b8009f3f"}, ContentCheck: "sample", LogDir: "/tmp/x", CreatedBefore: "2026-12-12T00:00:00Z"}
	}
	if err := ok().validate(); err != nil {
		t.Fatalf("valid dry-run opts rejected: %v", err)
	}
	applyOK := ok()
	applyOK.Apply, applyOK.ContentCheck = true, "all"
	if err := applyOK.validate(); err != nil {
		t.Fatalf("valid apply opts rejected: %v", err)
	}
	if _, err := parseCreatedBefore("2026-12-12"); err != nil {
		t.Fatalf("date-only cutoff rejected: %v", err)
	}

	cases := map[string]func(*nlmCleanupOpts){
		"tenant required":         func(o *nlmCleanupOpts) { o.TenantSlug = " " },
		"scope required":          func(o *nlmCleanupOpts) { o.ScopeID8s = nil },
		"scope must be 8 chars":   func(o *nlmCleanupOpts) { o.ScopeID8s = []string{"short"} },
		"bad content-check":       func(o *nlmCleanupOpts) { o.ContentCheck = "none" },
		"apply needs content all": func(o *nlmCleanupOpts) { o.Apply = true; o.ContentCheck = "sample" },
		"apply needs log dir":     func(o *nlmCleanupOpts) { o.Apply = true; o.ContentCheck = "all"; o.LogDir = "" },
		"apply needs created-before": func(o *nlmCleanupOpts) {
			o.Apply = true
			o.ContentCheck = "all"
			o.CreatedBefore = ""
		},
		"created-before not a date": func(o *nlmCleanupOpts) { o.CreatedBefore = "yesterday" },
		"rps above cap":             func(o *nlmCleanupOpts) { o.RPS = 11 },
		"rps negative":              func(o *nlmCleanupOpts) { o.RPS = -1 },
	}
	for name, mutate := range cases {
		o := ok()
		mutate(o)
		if err := o.validate(); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestNLMCleanupOpts_ValidateUntrashMode(t *testing.T) {
	// Untrash needs only the log dir (no tenant, scopes or database).
	o := &nlmCleanupOpts{UntrashFromLog: "/tmp/logs", ContentCheck: "sample"}
	if err := o.validate(); err != nil {
		t.Fatalf("dry-run untrash rejected: %v", err)
	}
	o.Apply = true
	if err := o.validate(); err != nil {
		t.Fatalf("apply untrash rejected (no content-check/created-before needed): %v", err)
	}
	o.RPS = 11
	if err := o.validate(); err == nil {
		t.Fatal("rps cap must also apply to untrash")
	}
	// Mixing the trashing selectors with untrash is refused (two modes at once).
	for name, mutate := range map[string]func(*nlmCleanupOpts){
		"scope":          func(o *nlmCleanupOpts) { o.ScopeID8s = []string{"b8009f3f"} },
		"created-before": func(o *nlmCleanupOpts) { o.CreatedBefore = "2026-12-14" },
		"max-trash":      func(o *nlmCleanupOpts) { o.MaxTrash = 5 },
	} {
		m := &nlmCleanupOpts{UntrashFromLog: "/tmp/logs", ContentCheck: "sample"}
		mutate(m)
		if err := m.validate(); err == nil {
			t.Errorf("%s with --untrash-from-log must be refused", name)
		}
	}
}

// The DB target is printed so a wrong database is visible, without credentials.
func TestDescribeDSN_HidesCredentials(t *testing.T) {
	for _, dsn := range []string{
		"postgres://goclaw:s3cr3t-pw@db.internal:5432/goclaw_prod?sslmode=disable",
		"host=db.internal port=5432 user=goclaw password=s3cr3t-pw dbname=goclaw_prod sslmode=disable",
	} {
		got := describeDSN(dsn)
		if strings.Contains(got, "s3cr3t-pw") || strings.Contains(got, "goclaw:") {
			t.Fatalf("describeDSN leaked credentials: %q", got)
		}
		if !strings.Contains(got, "db.internal") || !strings.Contains(got, "goclaw_prod") {
			t.Fatalf("describeDSN(%q) = %q, want host and dbname", dsn, got)
		}
	}
	if got := describeDSN("::::not a dsn"); strings.Contains(got, "::::") {
		t.Fatalf("unparseable DSN echoed back: %q", got)
	}
}

func TestNLMCleanupCmd_DefaultsToDryRunAndNoDefaultScopes(t *testing.T) {
	c := nlmCleanupCmd()
	if v := c.Flags().Lookup("apply").DefValue; v != "false" {
		t.Fatalf("--apply default = %s, want false (dry-run)", v)
	}
	if v := c.Flags().Lookup("scope-id8").DefValue; v != "[]" {
		t.Fatalf("--scope-id8 default = %s, want empty (explicit targets only)", v)
	}
	// No scope given → validation error before any I/O.
	c.SetArgs([]string{"--tenant-slug", "esmith"})
	c.SilenceUsage = true
	c.SilenceErrors = true
	err := c.Execute()
	if err == nil || !strings.Contains(err.Error(), "scope-id8") {
		t.Fatalf("err = %v, want a --scope-id8 validation error", err)
	}
}
