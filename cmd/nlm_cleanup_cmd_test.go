package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/nlmcleanup"
)

// A dry run never asks Drive, so it must not report a "not in trash" count.
func TestUntrashSummary_DryRunSaysNotChecked(t *testing.T) {
	rep := nlmcleanup.UntrashReport{PlannedOnly: 1}
	if got := untrashSummary(rep, false); !strings.Contains(got, "not in trash: not checked") {
		t.Fatalf("dry run summary = %q", got)
	}
	rep.NotTrashed = 1
	if got := untrashSummary(rep, true); !strings.Contains(got, "not in trash: 1 ") {
		t.Fatalf("apply summary = %q", got)
	}
}

func TestNLMCleanupOpts_Validate(t *testing.T) {
	ok := func() *nlmCleanupOpts {
		return &nlmCleanupOpts{TenantSlug: "acme", ScopeID8s: []string{"a1a1a1a1"}, ContentCheck: "sample", LogDir: "/tmp/x", CreatedBefore: "2026-12-12T00:00:00Z"}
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
		"scope":          func(o *nlmCleanupOpts) { o.ScopeID8s = []string{"a1a1a1a1"} },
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

func TestNLMCleanupOpts_OnlyIDsFileNeedsUntrashMode(t *testing.T) {
	ok := &nlmCleanupOpts{UntrashFromLog: "/tmp/logs", OnlyIDsFile: "/tmp/ids.txt", ContentCheck: "sample"}
	if err := ok.validate(); err != nil {
		t.Fatalf("untrash with an ids file rejected: %v", err)
	}
	for name, o := range map[string]*nlmCleanupOpts{
		"plain run":  {TenantSlug: "acme", ScopeID8s: []string{"a1a1a1a1"}, ContentCheck: "sample", LogDir: "/tmp/x", OnlyIDsFile: "/tmp/ids.txt"},
		"verify-log": {VerifyLog: "/tmp/logs", OnlyIDsFile: "/tmp/ids.txt", ContentCheck: "sample"},
	} {
		if err := o.validate(); err == nil {
			t.Errorf("%s: --only-ids-file without --untrash-from-log must be refused", name)
		}
	}
}

func TestNLMCleanupOpts_InspectPointersMode(t *testing.T) {
	ok := &nlmCleanupOpts{InspectPointers: true, TenantSlug: "t", ContentCheck: "sample"}
	if err := ok.validate(); err != nil {
		t.Fatalf("inspect-pointers with a tenant rejected: %v", err)
	}
	for name, o := range map[string]*nlmCleanupOpts{
		"no tenant":      {InspectPointers: true, ContentCheck: "sample"},
		"with apply":     {InspectPointers: true, TenantSlug: "t", Apply: true, ContentCheck: "all", LogDir: "/x", CreatedBefore: "2026-01-01"},
		"with scope":     {InspectPointers: true, TenantSlug: "t", ScopeID8s: []string{"aaaaaaaa"}, ContentCheck: "sample"},
		"with untrash":   {InspectPointers: true, TenantSlug: "t", UntrashFromLog: "/x", ContentCheck: "sample"},
		"with verify":    {InspectPointers: true, TenantSlug: "t", VerifyLog: "/x", ContentCheck: "sample"},
		"with max-trash": {InspectPointers: true, TenantSlug: "t", MaxTrash: 5, ContentCheck: "sample"},
	} {
		if err := o.validate(); err == nil {
			t.Errorf("%s: --inspect-pointers must be refused", name)
		}
	}
}

func TestNLMCleanupOpts_ValidateVerifyLogMode(t *testing.T) {
	// Verify needs only the log dir (and the database, loaded at run time).
	o := &nlmCleanupOpts{VerifyLog: "/tmp/logs", ContentCheck: "sample"}
	if err := o.validate(); err != nil {
		t.Fatalf("verify-log rejected: %v", err)
	}
	for name, mutate := range map[string]func(*nlmCleanupOpts){
		"apply":          func(o *nlmCleanupOpts) { o.Apply = true },
		"untrash":        func(o *nlmCleanupOpts) { o.UntrashFromLog = "/tmp/logs" },
		"scope":          func(o *nlmCleanupOpts) { o.ScopeID8s = []string{"a1a1a1a1"} },
		"created-before": func(o *nlmCleanupOpts) { o.CreatedBefore = "2026-12-14" },
		"max-trash":      func(o *nlmCleanupOpts) { o.MaxTrash = 5 },
	} {
		m := &nlmCleanupOpts{VerifyLog: "/tmp/logs", ContentCheck: "sample"}
		mutate(m)
		if err := m.validate(); err == nil {
			t.Errorf("%s with --verify-log must be refused", name)
		}
	}
}

func TestNLMCleanupOpts_CreatedBeforeInTheFutureIsRefused(t *testing.T) {
	o := &nlmCleanupOpts{TenantSlug: "acme", ScopeID8s: []string{"a1a1a1a1"}, ContentCheck: "sample", LogDir: "/tmp/x"}
	o.CreatedBefore = time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	if err := o.validate(); err == nil || !strings.Contains(err.Error(), "future") {
		t.Fatalf("err = %v, want a 'future' refusal", err)
	}
	o.CreatedBefore = time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	if err := o.validate(); err != nil {
		t.Fatalf("a past cutoff must be accepted: %v", err)
	}
}

// The operating prerequisite lives in the command help, not only in a runbook.
func TestNLMCleanupCmd_HelpStatesIngestMustBeDisabled(t *testing.T) {
	long := nlmCleanupCmd().Long
	for _, want := range []string{"GOCLAW_NLM_INGEST_ENABLED=false", "--created-before", "--verify-log", "OLDEST"} {
		if !strings.Contains(long, want) {
			t.Errorf("help text must mention %q", want)
		}
	}
}

// Unparseable or odd DSNs never print a fragment of the input.
func TestDescribeDSN_UnparseableNeverEchoes(t *testing.T) {
	for _, dsn := range []string{
		"postgres://user:p/ss@word@db.internal/goclaw",       // '/' in the password shifts the host
		"postgres://user:SECRETPW@/goclaw",                   // no host
		`host='db internal' password='SECRETPW' dbname=prod`, // quoted value with a space
		"host=db.internal password=SECRETPW",                 // no dbname
		"SECRETPW",
		"",
	} {
		got := describeDSN(dsn)
		if got != "host=? dbname=?" && !strings.HasPrefix(got, "host=db.internal") {
			t.Errorf("describeDSN(%q) = %q, want the fixed fallback", dsn, got)
		}
		if strings.Contains(got, "SECRETPW") || strings.Contains(got, "ss@word") {
			t.Errorf("describeDSN(%q) leaked: %q", dsn, got)
		}
	}
	if got := describeDSN("postgres://u:pw@db.internal:5432/goclaw_prod"); got != "host=db.internal:5432 dbname=goclaw_prod" {
		t.Errorf("well-formed DSN = %q", got)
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
	c.SetArgs([]string{"--tenant-slug", "acme"})
	c.SilenceUsage = true
	c.SilenceErrors = true
	err := c.Execute()
	if err == nil || !strings.Contains(err.Error(), "scope-id8") {
		t.Fatalf("err = %v, want a --scope-id8 validation error", err)
	}
}
