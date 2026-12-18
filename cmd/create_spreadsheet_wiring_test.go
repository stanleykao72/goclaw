package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

const spreadsheetTool = "create_spreadsheet"

type listOnlyBuiltinStore struct {
	store.BuiltinToolStore
	defs []store.BuiltinToolDef
}

func (s *listOnlyBuiltinStore) List(context.Context) ([]store.BuiltinToolDef, error) {
	return s.defs, nil
}

func TestCreateSpreadsheet_SeededOffAndPrivateOnly(t *testing.T) {
	for _, def := range builtinToolSeedData() {
		if def.Name == spreadsheetTool {
			if def.Enabled {
				t.Error("must be seeded disabled")
			}
			if got := string(def.Settings); got != `{"allowed_conversations":"direct"}` {
				t.Errorf("seeded settings %s", got)
			}
			return
		}
	}
	t.Fatal("not in the seed list")
}

// The tool is off from the moment it is registered, so a start-up whose tool
// list cannot be read does not open it. The stored switch turns it on and off.
func TestCreateSpreadsheet_FollowsTheSwitch(t *testing.T) {
	reg := tools.NewRegistry()
	st := &listOnlyBuiltinStore{defs: builtinToolSeedData()}
	registerSpreadsheetTool(reg, &store.Stores{BuiltinTools: st})
	call := func() string { return reg.Execute(context.Background(), spreadsheetTool, nil).ForLLM }
	if contains(reg.List(), spreadsheetTool) || !strings.Contains(call(), "unknown tool") {
		t.Fatal("available before the switch was read")
	}
	applyBuiltinToolDisables(context.Background(), st, reg)
	if contains(reg.List(), spreadsheetTool) {
		t.Fatal("seed defaults turned it on")
	}
	for i := range st.defs {
		st.defs[i].Enabled = st.defs[i].Enabled || st.defs[i].Name == spreadsheetTool
	}
	applyBuiltinToolDisables(context.Background(), st, reg)
	if !contains(reg.List(), spreadsheetTool) || strings.Contains(call(), "unknown tool") {
		t.Fatal("the switch did not turn it on")
	}
}

func TestCreateSpreadsheet_OnTheBridgeOnlyWhenEnabled(t *testing.T) {
	reg := tools.NewRegistry()
	registerSpreadsheetTool(reg, &store.Stores{})
	reg.Enable(spreadsheetTool)
	pe := tools.NewPolicyEngine(&config.ToolsConfig{})
	bridge := mcpbridge.NewBridgeServer(reg, "test", nil, pe, nil, nil, nil)

	full := &config.ToolPolicySpec{}
	if !contains(bridgeListFrom(t, bridge, full), spreadsheetTool) {
		t.Error("an allowed assistant cannot see it")
	}
	if contains(bridgeListFrom(t, bridge, nil), spreadsheetTool) {
		t.Error("a caller without a tool policy sees it")
	}
	if contains(bridgeListFrom(t, bridge, &config.ToolPolicySpec{Deny: []string{spreadsheetTool}}), spreadsheetTool) {
		t.Error("a denied assistant sees it")
	}
	reg.Disable(spreadsheetTool)
	if contains(bridgeListFrom(t, bridge, full), spreadsheetTool) {
		t.Error("still listed after it was turned off")
	}
}
