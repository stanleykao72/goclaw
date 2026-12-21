package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

func oneCellSpreadsheet(file string) map[string]any {
	return map[string]any{
		"filename": file,
		"sheets": []any{map[string]any{
			"name": "S", "columns": []any{map[string]any{"name": "A", "kind": "text"}}, "rows": []any{[]any{"x"}},
		}},
	}
}

// spreadsheetCaller is a model that calls create_spreadsheet once, whether or
// not it was offered.
type spreadsheetCaller struct {
	calls   int
	offered bool
}

func (p *spreadsheetCaller) Name() string         { return "scripted" }
func (p *spreadsheetCaller) DefaultModel() string { return "scripted-1" }
func (p *spreadsheetCaller) Chat(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	p.calls++
	for _, def := range req.Tools {
		p.offered = p.offered || def.Function.Name == spreadsheetTool
	}
	if p.calls > 1 {
		return &providers.ChatResponse{Content: "done", FinishReason: "stop"}, nil
	}
	return &providers.ChatResponse{FinishReason: "tool_calls", ToolCalls: []providers.ToolCall{
		{ID: "c1", Name: spreadsheetTool, Arguments: oneCellSpreadsheet("from-subagent")},
	}}, nil
}
func (p *spreadsheetCaller) ChatStream(ctx context.Context, req providers.ChatRequest, _ func(providers.StreamChunk)) (*providers.ChatResponse, error) {
	return p.Chat(ctx, req)
}

// A subagent keeps the private chat's session key and peer kind and does not go
// through the agent's tool policy, so only the fixed subagent deny list can stop
// it from making files, or from getting round a deny set for that agent.
func TestCreateSpreadsheet_NotForSubagents(t *testing.T) {
	for name, policy := range map[string]*config.ToolPolicySpec{
		"private chat":         {},
		"denied for the agent": {Deny: []string{spreadsheetTool}},
	} {
		t.Run(name, func(t *testing.T) {
			ws := filepath.Join(t.TempDir(), "u-1")
			if err := os.Mkdir(ws, 0o755); err != nil {
				t.Fatal(err)
			}
			ctx := store.WithTenantID(store.WithAgentID(context.Background(), uuid.New()), uuid.New())
			ctx = store.WithAgentMaxTokens(store.WithAgentContextWindow(ctx, 128_000), 8_192)
			ctx = store.WithUserID(ctx, "u-1")
			ctx = tools.WithToolAgentKey(ctx, "helper")
			ctx = tools.WithToolAgentPolicy(ctx, policy)
			ctx = tools.WithToolWorkspace(ctx, ws)
			ctx = tools.WithToolSessionKey(ctx, "agent:helper:chat:direct:u-1")
			ctx = tools.WithToolPeerKind(ctx, "direct")

			parent := tools.NewRegistry()
			registerSpreadsheetTool(parent, &store.Stores{})
			parent.Enable(spreadsheetTool)
			// The same context is good enough for the tool itself.
			if res := parent.Execute(ctx, spreadsheetTool, oneCellSpreadsheet("direct")); res.IsError {
				t.Fatalf("the parent context must be allowed: %s", res.ForLLM)
			}

			model := &spreadsheetCaller{}
			manager := tools.NewSubagentManager(model, nil, "scripted-1", nil, func() *tools.Registry {
				reg, _ := buildSubagentToolsRegistry(parent, ws, true, nil, nil)
				return reg
			}, tools.SubagentConfig{MaxConcurrent: 2, MaxSpawnDepth: 2, MaxChildrenPerAgent: 2})
			if _, _, _, err := manager.RunSync(ctx, "helper", 0, "make a file", "label", "", "chat", "u-1"); err != nil {
				t.Fatal(err)
			}
			if model.calls != 2 {
				t.Fatalf("the model was called %d times, want 2", model.calls)
			}
			if model.offered {
				t.Error("the tool was offered to a subagent")
			}
			if made, _ := filepath.Glob(filepath.Join(ws, "from-subagent*")); len(made) != 0 {
				t.Errorf("a subagent made %v", made)
			}
		})
	}
}

// The start-up wiring itself must register the tool.
func TestWireExtraTools_RegistersCreateSpreadsheet(t *testing.T) {
	reg := tools.NewRegistry()
	dir := t.TempDir()
	wireExtraTools(&store.Stores{}, reg, nil, dir, dir, config.Default().Agents.Defaults, dir, dir, false)
	if contains(reg.List(), spreadsheetTool) {
		t.Error("registered switched on")
	}
	reg.Enable(spreadsheetTool)
	if !contains(reg.List(), spreadsheetTool) {
		t.Error("not registered")
	}
}
