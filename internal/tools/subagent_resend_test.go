package tools

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
)

type noAnswerProvider struct {
	blockingSubagentProvider
	calls    atomic.Int32
	unmarked atomic.Int32
}

func (p *noAnswerProvider) Chat(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	p.calls.Add(1)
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
