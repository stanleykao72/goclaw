package agent

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// flushCallingProvider records the tools offered on the first flush call, asks
// for every tool in want regardless of what was offered (a model can name a tool
// it was not given), then ends the turn.
type flushCallingProvider struct {
	stubProvider
	want    []string
	offered []string
	results []providers.Message
	calls   int
}

func (p *flushCallingProvider) Chat(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	p.calls++
	if p.calls > 1 {
		for _, m := range req.Messages {
			if m.Role == "tool" {
				p.results = append(p.results, m)
			}
		}
		return &providers.ChatResponse{Content: "done", FinishReason: "stop"}, nil
	}
	for _, td := range req.Tools {
		if td.Function != nil {
			p.offered = append(p.offered, td.Function.Name)
		}
	}
	calls := make([]providers.ToolCall, 0, len(p.want))
	for i, name := range p.want {
		calls = append(calls, providers.ToolCall{ID: string(rune('a' + i)), Name: name, Arguments: map[string]any{}})
	}
	return &providers.ChatResponse{ToolCalls: calls, FinishReason: "tool_calls"}, nil
}

func TestRunMemoryFlush_AppliesAgentAndGlobalDeny(t *testing.T) {
	read := &mockExecTool{name: "read_file"}
	write := &mockExecTool{name: "write_file"} // denied by the agent
	shell := &mockExecTool{name: "exec"}       // denied globally
	off := &mockExecTool{name: "skill_search"} // disabled for the tenant
	reg := tools.NewRegistry()
	for _, tool := range []*mockExecTool{read, write, shell, off} {
		reg.Register(tool)
	}
	prov := &flushCallingProvider{want: []string{"write_file", "exec", "skill_search", "read_file"}}
	l := &Loop{
		id:              "a",
		agentUUID:       uuid.New(),
		provider:        prov,
		model:           "m",
		sessions:        &nopSessionStore{},
		tools:           reg,
		toolPolicy:      tools.NewPolicyEngine(&config.ToolsConfig{Deny: []string{"exec"}}),
		agentToolPolicy: &config.ToolPolicySpec{Deny: []string{"write_file"}},
		disabledTools:   map[string]bool{"skill_search": true},
	}

	l.runMemoryFlush(context.Background(), "s", &MemoryFlushSettings{Enabled: true, Prompt: "p", SystemPrompt: "sp"})

	if !slices.Equal(prov.offered, []string{"read_file"}) {
		t.Errorf("offered tools = %v, want only read_file", prov.offered)
	}
	if write.executed || shell.executed || off.executed {
		t.Errorf("denied tools executed: write_file=%v exec=%v skill_search=%v", write.executed, shell.executed, off.executed)
	}
	if !read.executed {
		t.Error("allowed tool read_file was not executed")
	}
	// Every requested call still gets a tool result, or the next request is malformed.
	if len(prov.results) != 4 {
		t.Errorf("tool results = %d, want 4", len(prov.results))
	}
}
