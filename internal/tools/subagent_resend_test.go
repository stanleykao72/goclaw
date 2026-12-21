package tools

import (
	"context"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

type noAnswerProvider struct {
	blockingSubagentProvider
	calls    atomic.Int32
	unmarked atomic.Int32
	last     atomic.Value // the last request's options
}

func (p *noAnswerProvider) Chat(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	p.calls.Add(1)
	p.last.Store(req.Options)
	if marked, _ := req.Options[providers.OptSideEffects].(bool); !marked {
		p.unmarked.Add(1)
	}
	return nil, providers.ErrAgyNoAnswer
}

func (p *noAnswerProvider) ChatStream(ctx context.Context, req providers.ChatRequest, _ func(providers.StreamChunk)) (*providers.ChatResponse, error) {
	return p.Chat(ctx, req)
}

func TestSubagentDoesNotRepeatATurnWithNoAnswer(t *testing.T) {
	provider := &noAnswerProvider{}
	manager := newMediaSubagentManager(provider)
	manager.RunSync(subagentTestContext("parent"), "parent", 0, "task", "label", "", "test", "chat")
	if calls, unmarked := provider.calls.Load(), provider.unmarked.Load(); calls != 1 || unmarked != 0 {
		t.Errorf("calls=%d without the side-effect mark=%d", calls, unmarked)
	}
}

// A provider that reaches the tools by another way than tool calls learns for
// whom the subagent works; others see no new top-level identity.
func TestSubagentNamesItsCaller(t *testing.T) {
	provider := &noAnswerProvider{}
	agent, tenant := uuid.New(), uuid.New()
	ctx := store.WithTenantID(store.WithAgentID(subagentTestContext("parent"), agent), tenant)
	ctx = WithToolWorkspace(store.WithSenderID(store.WithUserID(ctx, "u1"), "s1"), "/w")
	ctx = WithToolChatID(WithToolChannel(ctx, "ch"), "c1")
	ask := func(ctx context.Context) map[string]any {
		newMediaSubagentManager(provider).RunSync(ctx, "parent", 0, "task", "label", "", "ch", "c1")
		return provider.last.Load().(map[string]any)
	}
	opts := ask(ctx)
	who, _ := opts[providers.OptCallerIdentity].(map[string]any)
	for key, want := range map[string]any{providers.OptAgentID: agent.String(), providers.OptTenantID: tenant.String(), providers.OptUserID: "u1",
		providers.OptSenderID: "s1", providers.OptWorkspace: "/w", providers.OptChannel: "ch", providers.OptChatID: "c1"} {
		if who[key] != want {
			t.Errorf("%s=%v, want %v", key, who[key], want)
		}
		if _, ok := opts[key]; ok {
			t.Errorf("%s is set for every provider", key)
		}
	}
	// In the background it outlives the turn that started it.
	background := &noAnswerProvider{}
	turn, end := context.WithCancel(ctx)
	if _, err := newMediaSubagentManager(background).Spawn(turn, "parent", 0, "task", "label", "", "ch", "c1", "direct", nil); err != nil {
		t.Fatal(err)
	}
	end()
	for until := time.Now().Add(5 * time.Second); background.last.Load() == nil && time.Now().Before(until); {
		time.Sleep(10 * time.Millisecond)
	}
	later, _ := background.last.Load().(map[string]any)
	if got, _ := later[providers.OptCallerIdentity].(map[string]any); !maps.Equal(got, who) {
		t.Errorf("in the background: %v, want %v", got, who)
	}
	// Without an agent no subagent starts at all.
	if callerIdentity(store.WithUserID(context.Background(), "u1")) != nil {
		t.Error("an identity without an agent")
	}
	if _, ok := ask(WithDelegationID(ctx, "d1"))[providers.OptCallerIdentity]; ok {
		t.Error("the limits of a delegated run cannot be passed on, so no identity may be")
	}
}
