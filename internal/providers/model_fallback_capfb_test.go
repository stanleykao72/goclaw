package providers

import (
	"context"
	"errors"
	"strings"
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
	name     string
	err      error
	keys     []string
	suffixes []string
}

func (p *optsRecorder) Chat(_ context.Context, req ChatRequest) (*ChatResponse, error) {
	k, _ := req.Options[OptSessionKey].(string)
	p.keys = append(p.keys, k)
	sfx, _ := req.Options[OptCLISessionSuffix].(string)
	p.suffixes = append(p.suffixes, sfx)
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
	// The real ClaudeCLIProvider declares BypassesUsageCaps; the fake does too.
	p := NewModelFallbackProvider(
		FallbackCandidate{ProviderName: "anthropic-api", Model: "claude-sonnet-5-5", Provider: primary},
		[]FallbackCandidate{{ProviderName: fallbackName, Model: "sonnet", Provider: uncappedRecorder{fb}}}, 0, false)
	p.SetBudgetRefusal("t", testAgentKey(), func(err error) bool { return errors.Is(err, errTestCap) })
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
	// G5: OptSessionKey stays the original (tool layer / bridge see it); only
	// the CLI session suffix carries the monthly marker.
	const key, want = "agent:a:lw:group:C1", ":capfb-2026-12"
	if len(cli.keys) != 2 || cli.keys[0] != key || cli.keys[1] != key {
		t.Fatalf("OptSessionKey = %v, want the unchanged key twice", cli.keys)
	}
	if len(cli.suffixes) != 2 || cli.suffixes[0] != want || cli.suffixes[1] != want {
		t.Fatalf("CLI session suffixes = %v, want [%s %s] (same session across turns)", cli.suffixes, want, want)
	}
	_ = primary
}

func TestCapFallbackSessionChangesAcrossMonths(t *testing.T) {
	p, _, cli := capfbProvider(errTestCap, "claude-cli", time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC))
	chatKey(t, p, "k")
	p.now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }
	chatKey(t, p, "k")
	if len(cli.suffixes) != 2 || cli.suffixes[0] != ":capfb-2026-12" || cli.suffixes[1] != ":capfb-2027-01" {
		t.Fatalf("suffixes = %v, want a new session in the new month", cli.suffixes)
	}
	if cli.keys[0] != "k" || cli.keys[1] != "k" {
		t.Fatalf("OptSessionKey = %v, want unchanged", cli.keys)
	}
}

func TestNonBudgetFallbackKeepsSessionKey(t *testing.T) {
	p, _, cli := capfbProvider(&HTTPError{Status: 429, Body: "rate limited"}, "claude-cli", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	chatKey(t, p, "k")
	if len(cli.keys) != 1 || cli.keys[0] != "k" || cli.suffixes[0] != "" {
		t.Fatalf("keys = %v suffixes = %v, want unchanged key and no suffix for a non-budget fallback", cli.keys, cli.suffixes)
	}
}

// Before G2 this test pinned "after a cap refusal ANY next candidate is tried,
// with the session key unchanged". Now a candidate that is itself subject to
// usage caps is skipped (see model_fallback_uncapped_test.go); a cap-exempt
// non-claude-cli candidate is still reached with the key unchanged.
// G10: the monthly CLI suffix follows the same basis as the pass-through
// (BypassesUsageCaps), not the provider's configured name: WithClaudeCLIName
// can rename claude-cli, and a cap-exempt candidate under any name gets it.
func TestBudgetFallbackToExemptCandidateGetsSuffixWhateverItsName(t *testing.T) {
	primary := &optsRecorder{name: "anthropic-api", err: errTestCap}
	other := &uncappedRecorder{optsRecorder: &optsRecorder{name: "other-provider"}}
	p := NewModelFallbackProvider(
		FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary},
		[]FallbackCandidate{{ProviderName: "other-provider", Model: "sonnet", Provider: other}}, 0, false)
	p.SetBudgetRefusal("t", testAgentKey(), func(err error) bool { return errors.Is(err, errTestCap) })
	chatKey(t, p, "k")
	if len(other.keys) != 1 || other.keys[0] != "k" || len(other.suffixes) != 1 || !strings.HasPrefix(other.suffixes[0], ":capfb-") {
		t.Fatalf("keys = %v suffixes = %v, want key unchanged and a :capfb- suffix for a cap-exempt candidate", other.keys, other.suffixes)
	}
}

// uncappedRecorder is a candidate exempt from usage caps (like claude-cli).
type uncappedRecorder struct{ *optsRecorder }

func (uncappedRecorder) BypassesUsageCaps() bool { return true }
