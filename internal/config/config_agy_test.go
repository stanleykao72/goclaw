package config

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestAgyExternalMCPServers(t *testing.T) {
	for raw, want := range map[string][]string{
		`{}`:                             {"odoo"},
		`{"bridge_mcp_servers":null}`:    {"odoo"},
		`{"bridge_mcp_servers":[]}`:      {},
		`{"bridge_mcp_servers":["erp"]}`: {"erp"},
	} {
		var c AgyCLIConfig
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			t.Fatal(err)
		}
		if got := c.ExternalMCPServers(); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
}
