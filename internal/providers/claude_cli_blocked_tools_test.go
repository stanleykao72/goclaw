package providers

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Spec: gateway-bridge-security > CLI built-in tools stay blocked (design D7).
// Every CLI built-in tool stays disabled regardless of agent tool policy; tools
// are reachable only through the gateway bridge.

var allCLINativeTools = []string{
	"Bash", "Edit", "Glob", "Grep", "NotebookEdit", "Read", "TodoWrite", "WebFetch", "WebSearch", "Write",
}

// every GoClaw tool that has a CLI-native twin, i.e. what a permissive agent policy allows.
var policyAllowsAllEquivalents = []string{"exec", "edit", "write_file", "read_file", "web_fetch", "web_search"}

func disallowedFromArgs(t *testing.T, args []string) []string {
	t.Helper()
	i := slices.Index(args, "--disallowedTools")
	if i < 0 || i+1 >= len(args) {
		t.Fatalf("--disallowedTools missing from args: %v", args)
	}
	got := strings.Split(args[i+1], ",")
	slices.Sort(got)
	return got
}

func TestBuildArgs_PolicyAllowsExecStillBlocksAllNativeTools(t *testing.T) {
	p := NewClaudeCLIProvider("claude")
	sid := uuid.New()
	for name, allowed := range map[string][]string{
		"nil policy":                nil,
		"policy allows exec":        {"exec"},
		"policy allows everything":  policyAllowsAllEquivalents,
		"policy allows unrelated":   {"memory_search"},
		"policy allows exec + more": append([]string{"exec", "memory_search"}, policyAllowsAllEquivalents...),
	} {
		t.Run(name, func(t *testing.T) {
			// with an MCP bridge config AND without one (the old custom code skipped the flag when mcpConfigPath was empty)
			for _, mcpPath := range []string{"/tmp/mcp-config.json", ""} {
				args := p.buildArgs("sonnet", t.TempDir(), mcpPath, sid, "json", false, false, "", allowed)
				got := disallowedFromArgs(t, args)
				for _, tool := range allCLINativeTools {
					if !slices.Contains(got, tool) {
						t.Errorf("mcpPath=%q: CLI native tool %q is not disallowed (policy %v): %v", mcpPath, tool, allowed, got)
					}
				}
			}
		})
	}
}

func TestBuildArgs_DisableToolsBlocksAllNativeTools(t *testing.T) {
	p := NewClaudeCLIProvider("claude")
	args := p.buildArgs("sonnet", t.TempDir(), "", uuid.New(), "json", false, true, "", policyAllowsAllEquivalents)
	got := disallowedFromArgs(t, args)
	for _, tool := range allCLINativeTools {
		if !slices.Contains(got, tool) {
			t.Errorf("summoner mode: %q not disallowed: %v", tool, got)
		}
	}
}

func TestDisallowedCLITools_IgnoresPolicyInput(t *testing.T) {
	want := disallowedCLITools(nil)
	for _, allowed := range [][]string{{"exec"}, policyAllowsAllEquivalents} {
		if got := disallowedCLITools(allowed); !slices.Equal(got, want) {
			t.Fatalf("disallowedCLITools(%v) = %v, want the full list %v", allowed, got, want)
		}
	}
}
