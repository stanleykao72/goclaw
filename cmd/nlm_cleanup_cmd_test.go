package cmd

import (
	"strings"
	"testing"
)

func TestNLMCleanupOpts_Validate(t *testing.T) {
	ok := func() *nlmCleanupOpts {
		return &nlmCleanupOpts{TenantSlug: "esmith", ScopeID8s: []string{"b8009f3f"}, ContentCheck: "sample", LogDir: "/tmp/x"}
	}
	if err := ok().validate(); err != nil {
		t.Fatalf("valid dry-run opts rejected: %v", err)
	}

	cases := map[string]func(*nlmCleanupOpts){
		"tenant required":         func(o *nlmCleanupOpts) { o.TenantSlug = " " },
		"scope required":          func(o *nlmCleanupOpts) { o.ScopeID8s = nil },
		"scope must be 8 chars":   func(o *nlmCleanupOpts) { o.ScopeID8s = []string{"short"} },
		"bad content-check":       func(o *nlmCleanupOpts) { o.ContentCheck = "none" },
		"apply needs content all": func(o *nlmCleanupOpts) { o.Apply = true; o.ContentCheck = "sample" },
		"apply needs log dir":     func(o *nlmCleanupOpts) { o.Apply = true; o.ContentCheck = "all"; o.LogDir = "" },
		"rps above cap":           func(o *nlmCleanupOpts) { o.RPS = 11 },
		"rps negative":            func(o *nlmCleanupOpts) { o.RPS = -1 },
	}
	for name, mutate := range cases {
		o := ok()
		mutate(o)
		if err := o.validate(); err == nil {
			t.Errorf("%s: expected an error", name)
		}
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
