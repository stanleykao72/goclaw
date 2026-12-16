package agent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/pipeline"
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

	l.runMemoryFlush(context.Background(), "s", nil, flushTestSettings())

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

func flushTestSettings() *MemoryFlushSettings {
	return &MemoryFlushSettings{Enabled: true, Prompt: "p", SystemPrompt: "sp"}
}

// flushFixture builds a loop over mock tools whose provider names all of them.
func flushFixture(names ...string) (*Loop, *flushCallingProvider, map[string]*mockExecTool) {
	reg := tools.NewRegistry()
	mocks := make(map[string]*mockExecTool, len(names))
	for _, name := range names {
		mocks[name] = &mockExecTool{name: name}
		reg.Register(mocks[name])
	}
	prov := &flushCallingProvider{want: names}
	return &Loop{
		id:         "a",
		agentUUID:  uuid.New(),
		provider:   prov,
		model:      "m",
		sessions:   &nopSessionStore{},
		tools:      reg,
		toolPolicy: tools.NewPolicyEngine(&config.ToolsConfig{}),
	}, prov, mocks
}

// assertOnlyRan checks that the flush offered and executed exactly the tool want.
func assertOnlyRan(t *testing.T, prov *flushCallingProvider, mocks map[string]*mockExecTool, want string) {
	t.Helper()
	if !slices.Equal(prov.offered, []string{want}) {
		t.Errorf("offered tools = %v, want only %s", prov.offered, want)
	}
	for name, m := range mocks {
		if m.executed != (name == want) {
			t.Errorf("%s executed = %v", name, m.executed)
		}
	}
}

func TestRunMemoryFlush_AppliesRequestToolAllow(t *testing.T) {
	l, prov, mocks := flushFixture("read_file", "write_file", "exec")

	l.runMemoryFlush(context.Background(), "s", []string{"read_file"}, flushTestSettings())

	assertOnlyRan(t, prov, mocks, "read_file")
}

func TestRunMemoryFlush_RefusesHiddenSkillManage(t *testing.T) {
	l, prov, mocks := flushFixture("read_file", "skill_manage")

	l.runMemoryFlush(context.Background(), "s", nil, flushTestSettings())

	assertOnlyRan(t, prov, mocks, "read_file")
}

func TestRunMemoryFlush_NoPolicyRunsOnlyWhatIsOffered(t *testing.T) {
	l, prov, mocks := flushFixture("read_file", "exec")
	l.toolPolicy = nil
	l.disabledTools = map[string]bool{"exec": true}

	l.runMemoryFlush(context.Background(), "s", nil, flushTestSettings())

	assertOnlyRan(t, prov, mocks, "read_file")
}

// flushDueSessionStore reports a long history that has not been flushed yet.
type flushDueSessionStore struct{ *nopSessionStore }

func (s flushDueSessionStore) GetHistory(context.Context, string) []providers.Message {
	return []providers.Message{{Role: "user", Content: strings.Repeat("word ", 500)}}
}

func (s flushDueSessionStore) GetMemoryFlushCompactionCount(context.Context, string) int { return -1 }

// The pipeline reaches the flush two ways; both must carry the request's allow list.
func TestMemoryFlushCallers_PassRequestToolAllow(t *testing.T) {
	req := &RunRequest{SessionKey: "s", ToolAllow: []string{"read_file"}}

	t.Run("pipeline stage", func(t *testing.T) {
		l, prov, mocks := flushFixture("read_file", "write_file")

		state := &pipeline.RunState{Input: &pipeline.RunInput{SessionKey: "s", ToolAllow: req.ToolAllow}}
		if err := l.pipelineCallbacks(req, &runState{}).runMemoryFlush(context.Background(), state); err != nil {
			t.Fatal(err)
		}

		assertOnlyRan(t, prov, mocks, "read_file")
	})

	t.Run("post-run summarize", func(t *testing.T) {
		l, prov, mocks := flushFixture("read_file", "write_file")
		l.sessions = flushDueSessionStore{&nopSessionStore{}}
		l.hasMemory = true
		l.contextWindow = 100

		l.pipelineCallbacks(req, &runState{}).maybeSummarize(context.Background(), "s", false)

		assertOnlyRan(t, prov, mocks, "read_file")
	})
}
