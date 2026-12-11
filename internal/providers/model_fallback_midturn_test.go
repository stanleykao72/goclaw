package providers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// G3: a budget fallback may only start a turn. Once the turn already holds
// tool rounds (assistant tool_use / tool result after the last user message),
// the native loop has executed tools; handing the request to claude-cli would
// let a warm --resume session (which only receives the last user message)
// re-run the same write tools through the bridge.

func toolRoundReq() ChatRequest {
	return ChatRequest{
		Options: map[string]any{OptSessionKey: "k"},
		Messages: []Message{
			{Role: "system", Content: "s"},
			{Role: "user", Content: "log 2h on X"},
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "t1", Name: "create_timesheet"}}},
			{Role: "tool", ToolCallID: "t1", Content: "created"},
		},
	}
}

func TestBudgetRefusalMidTurnDoesNotReachClaudeCLI(t *testing.T) {
	p, primary, cli := capfbProvider(errTestCap, "claude-cli", fixedNow)
	_, err := p.Chat(context.Background(), toolRoundReq())
	var mid *MidTurnBudgetError
	if !errors.As(err, &mid) {
		t.Fatalf("error = %v, want *MidTurnBudgetError", err)
	}
	if !errors.Is(err, errTestCap) {
		t.Fatalf("MidTurnBudgetError must unwrap to the cap error, got %v", err)
	}
	if len(primary.keys) != 1 || len(cli.keys) != 0 {
		t.Fatalf("primary calls=%d claude-cli calls=%d, want 1 and 0", len(primary.keys), len(cli.keys))
	}
}

func TestBudgetRefusalAtTurnStartStillFallsBack(t *testing.T) {
	p, _, cli := capfbProvider(errTestCap, "claude-cli", fixedNow)
	req := toolRoundReq()
	req.Messages = req.Messages[:2] // system + user only: no tool round yet
	if _, err := p.Chat(context.Background(), req); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(cli.keys) != 1 {
		t.Fatalf("claude-cli calls = %d, want 1", len(cli.keys))
	}
}

func TestToolRoundOfEarlierTurnDoesNotBlockFallback(t *testing.T) {
	p, _, cli := capfbProvider(errTestCap, "claude-cli", fixedNow)
	req := toolRoundReq()
	req.Messages = append(req.Messages,
		Message{Role: "assistant", Content: "done"},
		Message{Role: "user", Content: "next question"}) // new turn: tool round is history
	if _, err := p.Chat(context.Background(), req); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(cli.keys) != 1 {
		t.Fatalf("claude-cli calls = %d, want 1", len(cli.keys))
	}
}

var fixedNow = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

// G7: the trace records one attempt per candidate actually called (through the
// hook). After a cap refusal the claude-cli attempt must be identifiable by
// provider name, and the refused primary must show up as an error attempt, so
// a degraded turn can be told apart from a normal one.
func TestCapFallbackAttemptsAreIdentifiableThroughHook(t *testing.T) {
	p, _, _ := capfbProvider(errTestCap, "claude-cli", fixedNow)
	type rec struct {
		provider string
		failed   bool
	}
	var got []rec
	before := func(_ context.Context, entry FallbackCandidate, _ ChatRequest) (FallbackAfterCall, error) {
		return func(_ *ChatResponse, err error, _ FallbackCallInfo) {
			got = append(got, rec{entry.ProviderName, err != nil})
		}, nil
	}
	req := ChatRequest{Options: map[string]any{OptSessionKey: "k"}, Messages: []Message{{Role: "user", Content: "q"}}}
	if _, err := p.ChatWithHook(context.Background(), req, before); err != nil {
		t.Fatalf("ChatWithHook: %v", err)
	}
	want := []rec{{"anthropic-api", true}, {"claude-cli", false}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("hook attempts = %+v, want %+v", got, want)
	}
}

// G9: the explicit flag from the loop decides the turn boundary; a trailing
// role=user message (a loop-injected warning or a follow-up) must not make a
// mid-turn request look like a turn start, for the fallback and for the sticky
// degrade alike.
func injectedUserReq() ChatRequest {
	r := toolRoundReq()
	r.Messages = append(r.Messages, Message{Role: "user", Content: "[System] repeating the same tool call"})
	r.Options[OptToolsExecutedThisTurn] = true
	return r
}

func TestToolsExecutedFlagBlocksFallbackDespiteTrailingUserMessage(t *testing.T) {
	p, primary, cli := capfbProvider(errTestCap, "claude-cli", fixedNow)
	_, err := p.Chat(context.Background(), injectedUserReq())
	var mid *MidTurnBudgetError
	if !errors.As(err, &mid) {
		t.Fatalf("error = %v, want *MidTurnBudgetError", err)
	}
	if len(primary.keys) != 1 || len(cli.keys) != 0 {
		t.Fatalf("primary calls=%d claude-cli calls=%d, want 1 and 0", len(primary.keys), len(cli.keys))
	}
}

func TestToolsExecutedFlagBeatsStickyDegrade(t *testing.T) {
	primary := &scriptedProvider{name: "api", errs: []error{errTestCap, nil}}
	cli := &scriptedProvider{name: "cli", errs: []error{nil}}
	p := stickyProvider(testAgentKey(), primary, scriptedExempt{cli}, dec(5))
	if _, err := p.Chat(context.Background(), smallReq()); err != nil { // sticks
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), injectedUserReq())
	if err != nil || resp.Content != "api" {
		t.Fatalf("resp=%v err=%v, want the primary to finish a turn that already ran tools", resp, err)
	}
}

// G12: the error says whether the next turn can degrade (a cap-exempt candidate
// exists), so the user message can tell a resend-would-fail case apart.
func TestMidTurnBudgetErrorReportsWhetherFallbackExists(t *testing.T) {
	p, _, _ := capfbProvider(errTestCap, "claude-cli", fixedNow)
	_, err := p.Chat(context.Background(), toolRoundReq())
	var mid *MidTurnBudgetError
	if !errors.As(err, &mid) || !mid.CanDegrade {
		t.Fatalf("with a cap-exempt candidate: err=%v CanDegrade=%v, want true", err, mid != nil && mid.CanDegrade)
	}

	primary := &optsRecorder{name: "anthropic-api", err: errTestCap}
	p2 := NewModelFallbackProvider(FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary}, nil, 0, false)
	p2.SetBudgetRefusal("t", testAgentKey(), func(err error) bool { return errors.Is(err, errTestCap) })
	_, err = p2.Chat(context.Background(), toolRoundReq())
	if !errors.As(err, &mid) || mid.CanDegrade {
		t.Fatalf("without a fallback: err=%v CanDegrade=%v, want false", err, mid != nil && mid.CanDegrade)
	}
}

// resettable stands in for a cap-exempt CLI candidate that can drop its own
// capfb session.
type resettable struct {
	*optsRecorder
	gotKey, gotSuffix string
	resetErr          error
	resets            int
}

func (r *resettable) BypassesUsageCaps() bool { return true }
func (r *resettable) ResetCapFallbackSession(key, suffix string) error {
	r.resets++
	r.gotKey, r.gotSuffix = key, suffix
	return r.resetErr
}

// G12 (ruling A): a mid-turn stop clears this month's capfb CLI session so the
// next degraded turn is cold and replays the loop history. A failing reset only
// logs a Warn; the user-facing error is unchanged.
func TestMidTurnBudgetStopClearsTheCurrentMonthCapfbSession(t *testing.T) {
	for name, resetErr := range map[string]error{"reset_ok": nil, "reset_fails": errors.New("disk on fire")} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(prev)

			cli := &resettable{optsRecorder: &optsRecorder{name: "claude-cli"}, resetErr: resetErr}
			primary := &optsRecorder{name: "anthropic-api", err: errTestCap}
			p := NewModelFallbackProvider(
				FallbackCandidate{ProviderName: "anthropic-api", Model: "m", Provider: primary},
				[]FallbackCandidate{{ProviderName: "claude-cli", Model: "sonnet", Provider: cli}}, 0, false)
			p.SetBudgetRefusal("t", testAgentKey(), func(err error) bool { return errors.Is(err, errTestCap) })
			p.now = func() time.Time { return fixedNow }
			_, err := p.Chat(context.Background(), toolRoundReq())
			var mid *MidTurnBudgetError
			if !errors.As(err, &mid) {
				t.Fatalf("error = %v, want *MidTurnBudgetError whatever the reset result", err)
			}
			if cli.resets != 1 || cli.gotKey != "k" || cli.gotSuffix != ":capfb-2026-12" {
				t.Fatalf("resets=%d key=%q suffix=%q, want one reset of k / :capfb-2026-12", cli.resets, cli.gotKey, cli.gotSuffix)
			}
			warned := strings.Contains(buf.String(), "level=WARN") && strings.Contains(buf.String(), "disk on fire")
			if (resetErr != nil) != warned {
				t.Fatalf("Warn about the failed reset = %v, want %v; log:\n%s", warned, resetErr != nil, buf.String())
			}
		})
	}
}

// G12 (3): a mid-turn stop also starts the sticky degrade, so the next turn goes
// straight to the cap-exempt candidate instead of probing the primary again.
func TestMidTurnBudgetStopStartsStickyDegrade(t *testing.T) {
	primary := &scriptedProvider{name: "api", errs: []error{errTestCap, nil}}
	cli := &scriptedProvider{name: "cli", errs: []error{nil}}
	p := stickyProvider(testAgentKey(), primary, scriptedExempt{cli}, dec(5))
	if _, err := p.Chat(context.Background(), toolRoundReq()); err == nil {
		t.Fatal("expected the mid-turn stop")
	}
	resp, err := p.Chat(context.Background(), smallReq())
	if err != nil || resp.Content != "cli" || primary.calls != 1 {
		t.Fatalf("next turn: resp=%v err=%v primary calls=%d, want the cli answer without touching the primary again", resp, err, primary.calls)
	}
}
