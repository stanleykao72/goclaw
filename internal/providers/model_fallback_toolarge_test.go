package providers

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// G23: an oversized message is the USER's problem, not the candidate's. It must
// not start a cooldown for the candidate, or one long message would make every
// other conversation of the same agent skip claude-cli for 30 seconds.

type tooLargeThenFineProvider struct{ calls int }

func (p *tooLargeThenFineProvider) Chat(_ context.Context, req ChatRequest) (*ChatResponse, error) {
	p.calls++
	if len(req.Messages) > 0 && req.Messages[0].Content == "huge" {
		return nil, fmt.Errorf("claude-cli: %w (999999 bytes, limit 98304)", ErrCLIMessageTooLarge)
	}
	return &ChatResponse{Content: "ok", FinishReason: "stop"}, nil
}
func (p *tooLargeThenFineProvider) ChatStream(ctx context.Context, req ChatRequest, _ func(StreamChunk)) (*ChatResponse, error) {
	return p.Chat(ctx, req)
}
func (p *tooLargeThenFineProvider) DefaultModel() string { return "m" }
func (p *tooLargeThenFineProvider) Name() string         { return "claude-cli" }

func TestOversizedMessageDoesNotCoolDownTheCandidate(t *testing.T) {
	cli := &tooLargeThenFineProvider{}
	fb := NewModelFallbackProvider(
		FallbackCandidate{ProviderName: "claude-cli", Model: "m", Provider: cli},
		nil, 0, true) // cooldown tracking on

	_, err := fb.Chat(context.Background(), ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "huge"}}})
	if !errors.Is(err, ErrCLIMessageTooLarge) {
		t.Fatalf("first request err = %v, want ErrCLIMessageTooLarge", err)
	}
	// The cooldown tracker lets ONE probe through during a cooldown, so a second
	// request alone would not prove it: check the tracker and send two more.
	if !fb.tracker.IsAvailable(CooldownKey("claude-cli", "m")) {
		t.Fatal("the oversized message put claude-cli into cooldown")
	}
	for i := 0; i < 2; i++ {
		resp, err := fb.Chat(context.Background(), ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "small"}}})
		if err != nil || resp == nil || resp.Content != "ok" {
			t.Fatalf("normal request %d: resp=%v err=%v; want it to reach the candidate", i, resp, err)
		}
	}
	if cli.calls != 3 {
		t.Fatalf("candidate calls = %d, want 3 (no request skipped by a cooldown)", cli.calls)
	}
}
