package providers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// G4 (controller ruling 2026-12-11): after an agent's first budget refusal in a
// UTC month, the rest of that month's turns skip the primary and go straight
// to the cap-exempt candidate, so API and CLI answers do not interleave (a
// warm capfb session would miss the API-answered turns). State is in memory:
// a gateway restart clears it, and each replica sticks on its own.

// scriptedProvider returns errs[i] on call i (nil = success, then repeats the
// last entry) and counts calls.
type scriptedProvider struct {
	name  string
	mu    sync.Mutex
	errs  []error
	calls int
}

func (s *scriptedProvider) Chat(_ context.Context, _ ChatRequest) (*ChatResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.calls
	s.calls++
	if i >= len(s.errs) {
		i = len(s.errs) - 1
	}
	if s.errs[i] != nil {
		return nil, s.errs[i]
	}
	return &ChatResponse{Content: s.name, FinishReason: "stop"}, nil
}
func (s *scriptedProvider) ChatStream(ctx context.Context, r ChatRequest, _ func(StreamChunk)) (*ChatResponse, error) {
	return s.Chat(ctx, r)
}
func (s *scriptedProvider) DefaultModel() string { return "m" }
func (s *scriptedProvider) Name() string         { return s.name }

type scriptedExempt struct{ *scriptedProvider }

func (scriptedExempt) BypassesUsageCaps() bool { return true }

func stickyProvider(agent string, primary *scriptedProvider, cli Provider, now func() time.Time) *ModelFallbackProvider {
	fallbacks := []FallbackCandidate{}
	if cli != nil {
		fallbacks = append(fallbacks, FallbackCandidate{ProviderName: "claude-cli", Model: "sonnet", Provider: cli})
	}
	p := NewModelFallbackProvider(FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary}, fallbacks, 0, false)
	p.SetBudgetRefusal("t", agent, func(err error) bool { return errors.Is(err, errTestCap) })
	p.now = now
	return p
}

func smallReq() ChatRequest {
	return ChatRequest{Options: map[string]any{OptSessionKey: "k"}, Messages: []Message{{Role: "user", Content: "q"}}}
}

func dec(day int) func() time.Time {
	return func() time.Time { return time.Date(2026, 12, day, 10, 0, 0, 0, time.UTC) }
}

func TestStickyAfterFirstRefusalSkipsPrimaryForRestOfMonth(t *testing.T) {
	primary := &scriptedProvider{name: "api", errs: []error{errTestCap, nil}} // 2nd call WOULD succeed
	cli := &scriptedProvider{name: "cli", errs: []error{nil}}
	p := stickyProvider("sticky-a1", primary, scriptedExempt{cli}, dec(5))
	for i := 0; i < 3; i++ {
		resp, err := p.Chat(context.Background(), smallReq())
		if err != nil || resp.Content != "cli" {
			t.Fatalf("turn %d: resp=%v err=%v, want the cli answer", i, resp, err)
		}
	}
	if primary.calls != 1 {
		t.Fatalf("primary calls = %d, want 1 (never retried after the first refusal)", primary.calls)
	}
	if cli.calls != 3 {
		t.Fatalf("cli calls = %d, want 3", cli.calls)
	}
}

func TestStickyEndsWhenUTCMonthChanges(t *testing.T) {
	primary := &scriptedProvider{name: "api", errs: []error{errTestCap, nil}}
	cli := &scriptedProvider{name: "cli", errs: []error{nil}}
	now := dec(31)
	p := stickyProvider("sticky-a2", primary, scriptedExempt{cli}, func() time.Time { return now() })
	if _, err := p.Chat(context.Background(), smallReq()); err != nil {
		t.Fatal(err)
	}
	now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }
	resp, err := p.Chat(context.Background(), smallReq())
	if err != nil || resp.Content != "api" {
		t.Fatalf("new month: resp=%v err=%v, want the primary to answer again", resp, err)
	}
}

func TestNonBudgetErrorDoesNotStick(t *testing.T) {
	primary := &scriptedProvider{name: "api", errs: []error{&HTTPError{Status: 429, Body: "rate limited"}, nil}}
	cli := &scriptedProvider{name: "cli", errs: []error{nil}}
	p := stickyProvider("sticky-a3", primary, scriptedExempt{cli}, dec(5))
	if r, _ := p.Chat(context.Background(), smallReq()); r == nil || r.Content != "cli" {
		t.Fatalf("first turn should fall back to cli, got %v", r)
	}
	resp, err := p.Chat(context.Background(), smallReq())
	if err != nil || resp.Content != "api" {
		t.Fatalf("second turn: resp=%v err=%v, want the primary (a 429 must not stick)", resp, err)
	}
}

func TestStickyIsPerAgent(t *testing.T) {
	primaryA := &scriptedProvider{name: "api-a", errs: []error{errTestCap}}
	pa := stickyProvider("sticky-agent-A", primaryA, scriptedExempt{&scriptedProvider{name: "cli", errs: []error{nil}}}, dec(5))
	primaryB := &scriptedProvider{name: "api-b", errs: []error{nil}}
	pb := stickyProvider("sticky-agent-B", primaryB, scriptedExempt{&scriptedProvider{name: "cli", errs: []error{nil}}}, dec(5))
	if _, err := pa.Chat(context.Background(), smallReq()); err != nil {
		t.Fatal(err)
	}
	resp, err := pb.Chat(context.Background(), smallReq())
	if err != nil || resp.Content != "api-b" {
		t.Fatalf("agent B: resp=%v err=%v, want its own primary (A's refusal must not stick for B)", resp, err)
	}
}

func TestNoStickyWithoutCapExemptCandidate(t *testing.T) {
	primary := &scriptedProvider{name: "api", errs: []error{errTestCap, nil}}
	p := stickyProvider("sticky-a5", primary, nil, dec(5))
	if _, err := p.Chat(context.Background(), smallReq()); err == nil {
		t.Fatal("expected the refusal to surface when nothing can serve")
	}
	resp, err := p.Chat(context.Background(), smallReq())
	if err != nil || resp.Content != "api" {
		t.Fatalf("resp=%v err=%v, want the primary tried again (nothing to stick to)", resp, err)
	}
}

func TestStickyDoesNotApplyMidTurn(t *testing.T) {
	primary := &scriptedProvider{name: "api", errs: []error{errTestCap, nil}}
	cli := &scriptedProvider{name: "cli", errs: []error{nil}}
	p := stickyProvider("sticky-a6", primary, scriptedExempt{cli}, dec(5))
	if _, err := p.Chat(context.Background(), smallReq()); err != nil { // sticks
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), toolRoundReq()) // turn already on the API
	if err != nil || resp.Content != "api" {
		t.Fatalf("mid-turn: resp=%v err=%v, want the primary to finish a turn that started on it", resp, err)
	}
}

func TestStickyLogsInfoOnceThenDebugPerSkip(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	primary := &scriptedProvider{name: "api", errs: []error{errTestCap}}
	p := stickyProvider("sticky-a7", primary, scriptedExempt{&scriptedProvider{name: "cli", errs: []error{nil}}}, dec(5))
	for i := 0; i < 3; i++ {
		if _, err := p.Chat(context.Background(), smallReq()); err != nil {
			t.Fatal(err)
		}
	}
	var infos, debugs int
	for _, ln := range strings.Split(buf.String(), "\n") {
		if !strings.Contains(ln, "sticky-a7") {
			continue
		}
		switch {
		case strings.Contains(ln, "level=INFO") && strings.Contains(ln, "model_fallback.budget_sticky") && strings.Contains(ln, "2026-12"):
			infos++
		case strings.Contains(ln, "level=DEBUG") && strings.Contains(ln, "model_fallback.sticky_skip_primary"):
			debugs++
		}
	}
	if infos != 1 || debugs != 2 {
		t.Fatalf("Info activations = %d (want 1), Debug skips = %d (want 2); log:\n%s", infos, debugs, buf.String())
	}
}

var testAgentSeq atomic.Int64

// testAgentKey returns a unique agent key so the process-wide monthly sticky
// degrade state of one test cannot leak into another.
func testAgentKey() string { return fmt.Sprintf("finance-agent-%d", testAgentSeq.Add(1)) }

// A budget refusal must not write a cooldown for the primary (it is not a
// provider failure; the cap resets at the month boundary). Moved here from
// providerresolve, where the tracker is not observable and repeated requests
// no longer reach the primary once the sticky degrade is on.
func TestBudgetRefusalWritesNoCooldown(t *testing.T) {
	primary := &scriptedProvider{name: "api", errs: []error{errTestCap}}
	cli := &scriptedProvider{name: "cli", errs: []error{nil}}
	p := NewModelFallbackProvider(
		FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary},
		[]FallbackCandidate{{ProviderName: "claude-cli", Model: "sonnet", Provider: scriptedExempt{cli}}}, 0, true)
	p.SetBudgetRefusal("t", testAgentKey(), func(err error) bool { return errors.Is(err, errTestCap) })
	p.now = dec(5)
	if _, err := p.Chat(context.Background(), smallReq()); err != nil {
		t.Fatal(err)
	}
	if p.tracker == nil {
		t.Fatal("cooldown tracker not enabled in this test")
	}
	if !p.tracker.IsAvailable(CooldownKey("anthropic-api", "m")) {
		t.Fatal("primary is cooling down after a budget refusal; it must stay available")
	}
}

// G8: AgentKey is unique only inside a tenant, so the sticky key must include
// the tenant: tenant A's refusal must not push tenant B's same-named agent
// onto claude-cli.
func TestStickyIsPerTenantForSameAgentKey(t *testing.T) {
	agent := testAgentKey()
	mk := func(tenant string, primary *scriptedProvider) *ModelFallbackProvider {
		p := NewModelFallbackProvider(
			FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary},
			[]FallbackCandidate{{ProviderName: "claude-cli", Model: "sonnet", Provider: scriptedExempt{&scriptedProvider{name: "cli", errs: []error{nil}}}}}, 0, false)
		p.SetBudgetRefusal(tenant, agent, func(err error) bool { return errors.Is(err, errTestCap) })
		p.now = dec(5)
		return p
	}
	a := mk("tenant-A", &scriptedProvider{name: "api-a", errs: []error{errTestCap}})
	primaryB := &scriptedProvider{name: "api-b", errs: []error{nil}}
	b := mk("tenant-B", primaryB)
	if _, err := a.Chat(context.Background(), smallReq()); err != nil {
		t.Fatal(err)
	}
	resp, err := b.Chat(context.Background(), smallReq())
	if err != nil || resp.Content != "api-b" || primaryB.calls != 1 {
		t.Fatalf("tenant B: resp=%v err=%v primary calls=%d, want its own primary to answer", resp, err, primaryB.calls)
	}
}

// G11: when the cap-exempt candidate itself fails after a budget refusal (or
// during the sticky month), say so with a Warn naming tenant, agent, month and
// reason, so "quota exhausted and the CLI is broken" is visible to operators.
func TestExemptCandidateFailureAfterBudgetRefusalLogsWarn(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	agent := testAgentKey()
	primary := &scriptedProvider{name: "api", errs: []error{errTestCap}}
	cli := &scriptedProvider{name: "cli", errs: []error{errors.New("cli exploded: exit 1")}}
	p := stickyProvider(agent, primary, scriptedExempt{cli}, dec(5))
	if _, err := p.Chat(context.Background(), smallReq()); err == nil {
		t.Fatal("expected an error: primary refused and the cli failed")
	}
	if _, err := p.Chat(context.Background(), smallReq()); err == nil { // sticky month
		t.Fatal("expected an error in the sticky month too")
	}
	n := 0
	for _, ln := range strings.Split(buf.String(), "\n") {
		if strings.Contains(ln, "level=WARN") && strings.Contains(ln, "model_fallback.cap_exempt_candidate_failed") &&
			strings.Contains(ln, agent) && strings.Contains(ln, "tenant=t") && strings.Contains(ln, "2026-12") &&
			strings.Contains(ln, "cli exploded") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("Warn lines = %d, want 2 (one per failed request); log:\n%s", n, buf.String())
	}
}
