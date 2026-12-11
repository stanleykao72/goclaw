package providers

import (
	"context"
	"errors"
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
