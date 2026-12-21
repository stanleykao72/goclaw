package mcp

import (
	"context"
	"slices"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// The tools of a server's own modules are named by the configuration: reading
// tools, writing tools, and writing tools that act for a supplier. Without it
// only the general tools are used. Deleting, running any method and the
// identity tools are refused whatever is listed.
func TestAgyExtraToolsFromConfig(t *testing.T) {
	var none config.AgyMCPToolRules
	plain := AgyLimits{WritableModels: []string{"project.task"}}
	extra := AgyLimits{WritableModels: []string{"project.task"}, ExtraReadTools: []string{"my_report", "unlink_records"},
		ExtraWriteTools: []string{"my_log", "execute_method"}, ExtraPartnerTools: []string{"my_progress"}}
	for name, want := range map[string][2]bool{ // without, with the configuration
		"search_records": {true, true}, "create_records": {true, true}, "upload_attachment": {true, true},
		"my_report": {false, true}, "my_log": {false, true}, "my_progress": {false, true},
		"unlink_records": {false, false}, "execute_method": {false, false}, "other": {false, false},
	} {
		if got := agyMayUseExternal(plain, none, name); got != want[0] {
			t.Errorf("%s without the configuration: %v", name, got)
		}
		if got := agyMayUseExternal(extra, none, name); got != want[1] {
			t.Errorf("%s with the configuration: %v", name, got)
		}
	}
	if agyMayUseExternal(extra, config.AgyMCPToolRules{Deny: []string{"my_log"}}, "my_log") {
		t.Error("deny did not win over the configured writing tools")
	}
}

// The gateway names the person for configured writing tools, as a supplier for
// those that act for one; configured reading tools are left as they are.
func TestAgyExtraToolsActForThePerson(t *testing.T) {
	ctx := WithAgyLimits(context.Background(), AgyLimits{ExtraReadTools: []string{"my_report"},
		ExtraWriteTools: []string{"my_log"}, ExtraPartnerTools: []string{"my_progress"}})
	ctx = store.WithSenderID(tools.WithToolChannelType(tools.WithBridgeSenderVerified(ctx), "chat"), "u-1")
	for tool, want := range map[string]map[string]any{
		"my_log":      {"on_behalf_of": "chat:u-1"},
		"my_progress": {"on_behalf_of_partner": "chat:u-1"},
		"my_report":   {"on_behalf_of": "chat:u-2"},
	} {
		got, why := agyWriteIdentity(ctx, tool, false, map[string]any{"on_behalf_of": "chat:u-2"})
		if why != "" || len(got) != 1 || got["on_behalf_of"] != want["on_behalf_of"] || got["on_behalf_of_partner"] != want["on_behalf_of_partner"] {
			t.Errorf("%s: %v %q", tool, got, why)
		}
	}
	// Without the configuration my_log is not a writing tool of agy's.
	plain := store.WithSenderID(tools.WithToolChannelType(tools.WithBridgeSenderVerified(agyCtx()), "chat"), "u-1")
	if got, _ := agyWriteIdentity(plain, "my_log", false, map[string]any{"on_behalf_of": "chat:u-2"}); got["on_behalf_of"] != "chat:u-2" {
		t.Errorf("my_log without the configuration: %v", got)
	}
}

// What is allowed outside the reading and writing tools, the configured ones
// included, is said at start-up.
func TestAgyAllowedOutsideListsCountsExtraTools(t *testing.T) {
	got := AgyAllowedOutsideLists(AgyLimits{ExtraReadTools: []string{"my_report"}, ExtraWriteTools: []string{"my_log"},
		ExternalTools: map[string]config.AgyMCPToolRules{"odoo": {Allow: []string{"my_report", "my_log", "my_other"}}}})
	if !slices.Equal(got, []string{"odoo/my_other"}) {
		t.Errorf("got %v", got)
	}
}
