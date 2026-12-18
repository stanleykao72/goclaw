package mcp

import (
	"slices"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

// agyAllowed are the bridge tools agy calls without asking. None of them runs a
// command on the host; cron can when cron.command_enabled is set, and is then
// denied by the gateway.
var agyAllowed = []string{
	"read_file", "write_file", "list_files", "edit",
	"web_search", "web_fetch", "browser",
	"memory_search", "memory_get", "notebook_recall", "remember_shared", "remember_agent",
	"skill_search", "use_skill",
	"read_image", "create_image", "tts", "create_spreadsheet",
	"cron", "message",
	"sessions_list", "session_status", "sessions_history", "sessions_send",
	"team_tasks", "delegate",
}

// A tool added to the bridge fails here until someone decides whether agy may
// use it: add it to agyAllowed, or to agycli.BridgeToolsDenied if it runs
// commands on the host.
func TestEveryBridgeToolIsSortedForAgy(t *testing.T) {
	for _, set := range []map[string]bool{BridgeToolNames, bridgeSurfaceCap} {
		for name := range set {
			if slices.Contains(agyAllowed, name) == slices.Contains(agycli.BridgeToolsDenied, name) {
				t.Errorf("%s must be either allowed or denied for agy", name)
			}
		}
	}
	if !slices.Contains(agycli.BridgeToolsDenied, "exec") {
		t.Error("exec must be denied")
	}
}
