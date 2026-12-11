package providers

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Cap-triggered fallback to claude-cli runs in its own CLI session so the
// first degraded turn is cold (loop history replayed as a preamble) and later
// turns of the same month resume it. Spec addition (controller ruling
// 2026-12-11): suffix ":capfb-YYYY-MM", month boundary in UTC, the same clock
// the monthly usage-cap window uses (store/pg usageWindow).

var errTestCap = errors.New("test usage cap exceeded")

type optsRecorder struct {
	name string
	err  error
	keys []string
}

func (p *optsRecorder) Chat(_ context.Context, req ChatRequest) (*ChatResponse, error) {
	k, _ := req.Options[OptSessionKey].(string)
	p.keys = append(p.keys, k)
	if p.err != nil {
		return nil, p.err
	}
	return &ChatResponse{Content: p.name, FinishReason: "stop"}, nil
}
func (p *optsRecorder) ChatStream(ctx context.Context, req ChatRequest, _ func(StreamChunk)) (*ChatResponse, error) {
	return p.Chat(ctx, req)
}
func (p *optsRecorder) DefaultModel() string { return "m" }
func (p *optsRecorder) Name() string         { return p.name }

func capfbProvider(primaryErr error, fallbackName string, now time.Time) (*ModelFallbackProvider, *optsRecorder, *optsRecorder) {
	primary := &optsRecorder{name: "anthropic-api", err: primaryErr}
	fb := &optsRecorder{name: fallbackName}
	p := NewModelFallbackProvider(
		FallbackCandidate{ProviderName: "anthropic-api", Model: "claude-sonnet-5-5", Provider: primary},
		[]FallbackCandidate{{ProviderName: fallbackName, Model: "sonnet", Provider: fb}}, 0, false)
	p.SetBudgetRefusal("finance-agent", func(err error) bool { return errors.Is(err, errTestCap) })
	p.now = func() time.Time { return now }
	return p, primary, fb
}

func chatKey(t *testing.T, p *ModelFallbackProvider, key string) {
	t.Helper()
	_, err := p.Chat(context.Background(), ChatRequest{Options: map[string]any{OptSessionKey: key}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
}

func TestCapFallbackToClaudeCLIUsesMonthlySession(t *testing.T) {
	dec := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	p, primary, cli := capfbProvider(errTestCap, "claude-cli", dec)
	chatKey(t, p, "agent:a:lw:group:C1")
	chatKey(t, p, "agent:a:lw:group:C1")
	want := "agent:a:lw:group:C1:capfb-2026-12"
	if len(cli.keys) != 2 || cli.keys[0] != want || cli.keys[1] != want {
		t.Fatalf("claude-cli session keys = %v, want [%s %s] (same session across turns)", cli.keys, want, want)
	}
	_ = primary
}

func TestCapFallbackSessionChangesAcrossMonths(t *testing.T) {
	p, _, cli := capfbProvider(errTestCap, "claude-cli", time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC))
	chatKey(t, p, "k")
	p.now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }
	chatKey(t, p, "k")
	if len(cli.keys) != 2 || cli.keys[0] != "k:capfb-2026-12" || cli.keys[1] != "k:capfb-2027-01" {
		t.Fatalf("keys = %v, want a new session in the new month", cli.keys)
	}
}

func TestNonBudgetFallbackKeepsSessionKey(t *testing.T) {
	p, _, cli := capfbProvider(&HTTPError{Status: 429, Body: "rate limited"}, "claude-cli", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	chatKey(t, p, "k")
	if len(cli.keys) != 1 || cli.keys[0] != "k" {
		t.Fatalf("keys = %v, want unchanged key for a non-budget fallback", cli.keys)
	}
}

func TestBudgetFallbackToOtherCandidateKeepsSessionKey(t *testing.T) {
	p, _, other := capfbProvider(errTestCap, "other-provider", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	chatKey(t, p, "k")
	if len(other.keys) != 1 || other.keys[0] != "k" {
		t.Fatalf("keys = %v, want unchanged key for a non claude-cli candidate", other.keys)
	}
}
