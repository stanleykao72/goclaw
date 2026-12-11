package providerresolve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/bgalert"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/usage/caps"
)

// Spec: gateway-api-cost-controls > "Exhausted limit falls back to claude-cli".
// A usage-cap refusal (ErrCapExceeded / ErrPricingUnknown) on the primary must
// move the request to the configured fallback candidate, without cooldown and
// without billing alerts, and the fallback must be observable at Warn.

type countingProvider struct {
	name  string
	model string
	err   error
	calls int
}

func (p *countingProvider) Chat(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	p.calls++
	if p.err != nil {
		return nil, p.err
	}
	return &providers.ChatResponse{Content: p.name + ":" + req.Model, FinishReason: "stop"}, nil
}

func (p *countingProvider) ChatStream(ctx context.Context, req providers.ChatRequest, _ func(providers.StreamChunk)) (*providers.ChatResponse, error) {
	return p.Chat(ctx, req)
}

// BypassesUsageCaps: stands in for the real ClaudeCLIProvider (cap-exempt).
func (p *countingProvider) BypassesUsageCaps() bool { return true }
func (p *countingProvider) DefaultModel() string    { return p.model }
func (p *countingProvider) Name() string            { return p.name }

const fallbackJSON = `{"enabled":true,"candidates":[{"provider":"claude-cli","model":"sonnet"}]}`

// budgetAgent resolves an agent on primary "anthropic-api" with a claude-cli
// fallback exactly as the production config will be.
func budgetAgent(t *testing.T, primary, cli *countingProvider, fallbackCfg string) providers.Provider {
	t.Helper()
	tenantID := uuid.New()
	reg := providers.NewRegistry(nil)
	reg.RegisterForTenant(tenantID, primary)
	if cli != nil {
		reg.RegisterForTenant(tenantID, cli)
	}
	agent := &store.AgentData{
		TenantID:      tenantID,
		AgentKey:      "finance-agent",
		Provider:      "anthropic-api",
		Model:         "claude-sonnet-5-5",
		ModelFallback: json.RawMessage(fallbackCfg),
	}
	resolved, err := ResolveAgentProvider(reg, agent)
	if err != nil {
		t.Fatalf("ResolveAgentProvider: %v", err)
	}
	return resolved
}

// capRefusingHook mimics the usage-cap reservation hook: the primary candidate
// is refused with err, every other candidate passes. It counts primary calls.
func capRefusingHook(refusal error, primaryTries *int) providers.FallbackBeforeCall {
	return func(_ context.Context, entry providers.FallbackCandidate, _ providers.ChatRequest) (providers.FallbackAfterCall, error) {
		if entry.ProviderName == "anthropic-api" {
			*primaryTries++
			return nil, refusal
		}
		return nil, nil
	}
}

func chatWithHook(t *testing.T, p providers.Provider, hook providers.FallbackBeforeCall) (*providers.ChatResponse, error) {
	t.Helper()
	fb, ok := p.(*providers.ModelFallbackProvider)
	if !ok {
		t.Fatalf("resolved provider is %T, want *ModelFallbackProvider", p)
	}
	return fb.ChatWithHook(context.Background(), providers.ChatRequest{Model: "claude-sonnet-5-5"}, hook)
}

func captureWarn(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestCapRefusalFallsBackToClaudeCLI(t *testing.T) {
	cases := map[string]error{
		"cap_exceeded":      caps.ErrCapExceeded,
		"cap_wrapped":       fmt.Errorf("reserve usage: %w", caps.ErrCapExceeded),
		"pricing_unknown":   fmt.Errorf("%w: claude-sonnet-5-5", caps.ErrPricingUnknown),
		"pricing_unwrapped": caps.ErrPricingUnknown,
	}
	for name, refusal := range cases {
		t.Run(name, func(t *testing.T) {
			primary := &countingProvider{name: "anthropic-api", model: "claude-sonnet-5-5"}
			cli := &countingProvider{name: "claude-cli", model: "sonnet"}
			tries := 0
			resp, err := chatWithHook(t, budgetAgent(t, primary, cli, fallbackJSON), capRefusingHook(refusal, &tries))
			if err != nil {
				t.Fatalf("Chat error = %v, want fallback to claude-cli", err)
			}
			if resp.Content != "claude-cli:sonnet" {
				t.Fatalf("reply came from %q, want claude-cli:sonnet", resp.Content)
			}
			if primary.calls != 0 || cli.calls != 1 {
				t.Fatalf("calls primary=%d cli=%d, want 0/1", primary.calls, cli.calls)
			}
		})
	}
}

func TestOtherUnknownErrorStillDoesNotFallBack(t *testing.T) {
	primary := &countingProvider{name: "anthropic-api", model: "claude-sonnet-5-5"}
	cli := &countingProvider{name: "claude-cli", model: "sonnet"}
	boom := errors.New("request serialization failed")
	hook := func(_ context.Context, entry providers.FallbackCandidate, _ providers.ChatRequest) (providers.FallbackAfterCall, error) {
		if entry.ProviderName == "anthropic-api" {
			return nil, boom
		}
		return nil, nil
	}
	_, err := chatWithHook(t, budgetAgent(t, primary, cli, fallbackJSON), hook)
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want the original unknown error", err)
	}
	if cli.calls != 0 {
		t.Fatalf("claude-cli calls = %d, want 0 for a non-budget unknown error", cli.calls)
	}
}

// A cap refusal must not cool the primary down: the next request tries the
// primary again (so the month rollover is picked up at once).
func TestCapRefusalDoesNotCooldownPrimary(t *testing.T) {
	primary := &countingProvider{name: "anthropic-api", model: "claude-sonnet-5-5"}
	cli := &countingProvider{name: "claude-cli", model: "sonnet"}
	p := budgetAgent(t, primary, cli, fallbackJSON)
	tries := 0
	hook := capRefusingHook(caps.ErrCapExceeded, &tries)
	for i := 0; i < 4; i++ {
		if _, err := chatWithHook(t, p, hook); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if tries != 4 {
		t.Fatalf("primary was offered to the cap hook %d times over 4 requests, want 4 (no cooldown)", tries)
	}
}

// bgalert's verdict on cap errors must not change: they are not billing alerts.
func TestCapRefusalIsNotAnAlertableError(t *testing.T) {
	for _, err := range []error{caps.ErrCapExceeded, fmt.Errorf("x: %w", caps.ErrPricingUnknown)} {
		if reason, alertable := bgalert.IsAlertableError(err); alertable {
			t.Fatalf("IsAlertableError(%v) = (%s, true), want not alertable", err, reason)
		}
	}
}

func TestCapTriggeredFallbackLogsWarn(t *testing.T) {
	buf := captureWarn(t)
	primary := &countingProvider{name: "anthropic-api", model: "claude-sonnet-5-5"}
	cli := &countingProvider{name: "claude-cli", model: "sonnet"}
	tries := 0
	if _, err := chatWithHook(t, budgetAgent(t, primary, cli, fallbackJSON), capRefusingHook(caps.ErrCapExceeded, &tries)); err != nil {
		t.Fatal(err)
	}
	var hit string
	for _, ln := range strings.Split(buf.String(), "\n") {
		if strings.Contains(ln, "level=WARN") && strings.Contains(ln, "finance-agent") {
			hit = ln
		}
	}
	if hit == "" {
		t.Fatalf("no Warn naming the agent for a cap-triggered fallback; log:\n%s", buf.String())
	}
	if !strings.Contains(hit, "usage_cap") && !strings.Contains(hit, "cap") {
		t.Fatalf("Warn does not carry the reason: %s", hit)
	}
}

// Fallback also fails: explicit failure, and no provider outside the configured
// candidates is tried.
func TestCapRefusalThenFallbackFailureIsExplicit(t *testing.T) {
	primary := &countingProvider{name: "anthropic-api", model: "claude-sonnet-5-5"}
	cli := &countingProvider{name: "claude-cli", model: "sonnet", err: &providers.HTTPError{Status: 500, Body: "cli down"}}
	other := &countingProvider{name: "other-provider", model: "x"}
	tenantID := uuid.New()
	reg := providers.NewRegistry(nil)
	for _, p := range []providers.Provider{primary, cli, other} {
		reg.RegisterForTenant(tenantID, p)
	}
	agent := &store.AgentData{TenantID: tenantID, AgentKey: "finance-agent", Provider: "anthropic-api",
		Model: "claude-sonnet-5-5", ModelFallback: json.RawMessage(fallbackJSON)}
	resolved, err := ResolveAgentProvider(reg, agent)
	if err != nil {
		t.Fatal(err)
	}
	tries := 0
	_, err = chatWithHook(t, resolved, capRefusingHook(caps.ErrCapExceeded, &tries))
	if err == nil {
		t.Fatal("want an error when the fallback also fails")
	}
	var sum *providers.FailoverSummaryError
	if !errors.As(err, &sum) {
		t.Fatalf("error = %T %v, want *FailoverSummaryError naming every attempt", err, err)
	}
	if len(sum.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2 (primary refusal + claude-cli)", len(sum.Attempts))
	}
	if other.calls != 0 {
		t.Fatalf("unconfigured provider was tried %d times, want 0", other.calls)
	}
}

// A configured candidate that cannot be resolved is logged at Warn instead of
// being dropped silently.
func TestMissingFallbackCandidateLogsWarn(t *testing.T) {
	buf := captureWarn(t)
	primary := &countingProvider{name: "anthropic-api", model: "claude-sonnet-5-5"}
	_ = budgetAgent(t, primary, nil, fallbackJSON) // claude-cli not registered
	var hit string
	for _, ln := range strings.Split(buf.String(), "\n") {
		if strings.Contains(ln, "level=WARN") && strings.Contains(ln, "claude-cli") && strings.Contains(ln, "finance-agent") {
			hit = ln
		}
	}
	if hit == "" {
		t.Fatalf("no Warn naming agent and missing candidate; log:\n%s", buf.String())
	}
}
