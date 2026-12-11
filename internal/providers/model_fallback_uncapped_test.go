package providers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// G2 (controller review): after a usage-cap refusal only candidates that are
// exempt from usage caps may be tried. A paid candidate would just move spend
// to another capped source; it is skipped with a Warn. Non-budget failures
// keep the existing "try the next candidate" behaviour.

func paidAndCLI(primaryErr error) (*ModelFallbackProvider, *optsRecorder, *optsRecorder, *optsRecorder) {
	primary := &optsRecorder{name: "anthropic-api", err: primaryErr}
	paid := &optsRecorder{name: "paid-other"}
	cli := &optsRecorder{name: "claude-cli"}
	p := NewModelFallbackProvider(
		FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary},
		[]FallbackCandidate{
			{ProviderName: "paid-other", Model: "m2", Provider: paid},
			{ProviderName: "claude-cli", Model: "sonnet", Provider: uncappedRecorder{cli}},
		}, 0, false)
	p.SetBudgetRefusal("t", testAgentKey(), func(err error) bool { return errors.Is(err, errTestCap) })
	return p, primary, paid, cli
}

func TestBudgetRefusalSkipsCappedCandidateAndLogsWarn(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	p, _, paid, cli := paidAndCLI(errTestCap)
	chatKey(t, p, "k")
	if len(paid.keys) != 0 {
		t.Fatalf("paid candidate was tried %d times after a cap refusal, want 0", len(paid.keys))
	}
	if len(cli.keys) != 1 {
		t.Fatalf("claude-cli calls = %d, want 1", len(cli.keys))
	}
	var hit string
	for _, ln := range strings.Split(buf.String(), "\n") {
		if strings.Contains(ln, "level=WARN") && strings.Contains(ln, "paid-other") && strings.Contains(ln, "finance-agent") {
			hit = ln
		}
	}
	if hit == "" {
		t.Fatalf("no Warn naming the skipped paid candidate; log:\n%s", buf.String())
	}
}

func TestBudgetRefusalWithOnlyCappedCandidatesFailsExplicitly(t *testing.T) {
	primary := &optsRecorder{name: "anthropic-api", err: errTestCap}
	paid := &optsRecorder{name: "paid-other"}
	p := NewModelFallbackProvider(
		FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary},
		[]FallbackCandidate{{ProviderName: "paid-other", Model: "m2", Provider: paid}}, 0, false)
	p.SetBudgetRefusal("t", testAgentKey(), func(err error) bool { return errors.Is(err, errTestCap) })
	_, err := p.Chat(context.Background(), ChatRequest{})
	var sum *FailoverSummaryError
	if !errors.As(err, &sum) {
		t.Fatalf("error = %v, want *FailoverSummaryError", err)
	}
	if len(paid.keys) != 0 {
		t.Fatalf("paid candidate tried %d times, want 0", len(paid.keys))
	}
}

func TestNonBudgetFailureStillTriesPaidCandidate(t *testing.T) {
	p, _, paid, _ := paidAndCLI(&HTTPError{Status: 429, Body: "rate limited"})
	chatKey(t, p, "k")
	if len(paid.keys) != 1 {
		t.Fatalf("paid candidate calls = %d after a non-budget failure, want 1 (unchanged behaviour)", len(paid.keys))
	}
}

func TestClaudeCLIProviderBypassesUsageCaps(t *testing.T) {
	var p Provider = NewClaudeCLIProvider("claude")
	u, ok := p.(interface{ BypassesUsageCaps() bool })
	if !ok || !u.BypassesUsageCaps() {
		t.Fatal("ClaudeCLIProvider must declare that it bypasses usage caps")
	}
}

// G6: when every candidate ends up refused by the usage cap, the summary still
// answers errors.Is(err, <cap sentinel>) so callers can recognise it. Only
// budget-refusal attempts are unwrapped: other attempt errors (a timeout, say)
// must not start matching through the summary.
func TestFailoverSummaryUnwrapsBudgetRefusalsOnly(t *testing.T) {
	primary := &optsRecorder{name: "anthropic-api", err: errTestCap}
	paid := &optsRecorder{name: "paid-other"}
	p := NewModelFallbackProvider(
		FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary},
		[]FallbackCandidate{{ProviderName: "paid-other", Model: "m2", Provider: paid}}, 0, false)
	p.SetBudgetRefusal("t", testAgentKey(), func(err error) bool { return errors.Is(err, errTestCap) })
	_, err := p.Chat(context.Background(), ChatRequest{})
	if !errors.Is(err, errTestCap) {
		t.Fatalf("errors.Is(summary, cap sentinel) = false; err = %v", err)
	}

	other := &FailoverSummaryError{Attempts: []FailoverAttempt{{
		Classification: FailoverClassification{Kind: "reason"},
		Err:            context.DeadlineExceeded,
	}}}
	if errors.Is(other, context.DeadlineExceeded) || errors.Is(other, errTestCap) {
		t.Fatal("non-budget attempt errors must not be reachable through errors.Is on the summary")
	}
}

// G10: candidates skipped because they are capped (or the primary skipped by
// the sticky degrade) do not use up max_attempts; otherwise the cap-exempt
// candidate behind them is never reached.
func TestMaxAttemptsIgnoresCapSkippedCandidates(t *testing.T) {
	primary := &optsRecorder{name: "anthropic-api", err: errTestCap}
	paid := &optsRecorder{name: "paid-other"}
	cli := &optsRecorder{name: "claude-cli"}
	p := NewModelFallbackProvider(
		FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary},
		[]FallbackCandidate{
			{ProviderName: "paid-other", Model: "m2", Provider: paid},
			{ProviderName: "claude-cli", Model: "sonnet", Provider: uncappedRecorder{cli}},
		}, 2, false) // max_attempts = 2: primary + one more
	p.SetBudgetRefusal("t", testAgentKey(), func(err error) bool { return errors.Is(err, errTestCap) })
	if _, err := p.Chat(context.Background(), ChatRequest{}); err != nil {
		t.Fatalf("Chat: %v (the cap-exempt candidate must still be reached)", err)
	}
	if len(cli.keys) != 1 {
		t.Fatalf("claude-cli calls = %d, want 1", len(cli.keys))
	}
}
