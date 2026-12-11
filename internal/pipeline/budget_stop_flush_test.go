package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
)

// G12 (user ruling 858.b): when the usage cap stops a turn in the middle
// (providers.MidTurnBudgetError), the work already done must be in the session:
// the checkpoint stage flushes only every 5th iteration (never iteration 0) and
// an iteration-stage error returns before FinalizeStage, so without an explicit
// flush the tool results of the interrupted turn are lost and the next turn
// (API or the CLI's cold preamble) would redo them.

func runInterrupted(t *testing.T, stageErr error) (flushed []providers.Message, err error) {
	t.Helper()
	tool := &mockStage{name: "tool", execFn: func(_ context.Context, st *RunState) error {
		st.Messages.AppendPending(providers.Message{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "t1", Name: "create_timesheet"}}})
		st.Messages.AppendPending(providers.Message{Role: "tool", ToolCallID: "t1", Content: "created"})
		return nil
	}}
	think := &mockStage{name: "think", execFn: func(_ context.Context, st *RunState) error {
		if st.Iteration == 1 {
			return stageErr
		}
		return nil
	}}
	p := NewPipeline(nil, []Stage{tool, think}, nil, PipelineDeps{
		Config: PipelineConfig{MaxIterations: 3, CheckpointInterval: 5},
		FlushMessages: func(_ context.Context, _ string, msgs []providers.Message) error {
			flushed = append(flushed, msgs...)
			return nil
		},
	})
	_, err = p.Run(context.Background(), buildMinimalRunState())
	return flushed, err
}

func TestMidTurnBudgetStopFlushesTheTurnSoFar(t *testing.T) {
	flushed, err := runInterrupted(t, &providers.MidTurnBudgetError{Err: errors.New("cap")})
	var mid *providers.MidTurnBudgetError
	if !errors.As(err, &mid) {
		t.Fatalf("error = %v, want the MidTurnBudgetError to still be returned", err)
	}
	var sawCall, sawResult, sawNote bool
	for _, m := range flushed {
		switch {
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			sawCall = true
		case m.Role == "tool" && m.Content == "created":
			sawResult = true
		case m.Role == "assistant" && strings.Contains(strings.ToLower(m.Content), "interrupted"):
			sawNote = true
		}
	}
	if !sawCall || !sawResult {
		t.Fatalf("flushed = %+v, want the assistant tool call and the tool result", flushed)
	}
	if !sawNote {
		t.Fatalf("flushed = %+v, want an assistant note saying the turn was interrupted by the quota", flushed)
	}
}

// G19: the DB write behind a budget stop is UpdateMetadata (sessions.Save). This
// test needs no build tag (CI adds `-tags integration` only for tests/), so the
// wiring is covered by the default `go test ./...`.
func TestMidTurnBudgetStopCallsUpdateMetadataWithTheMessageCount(t *testing.T) {
	var calls int
	var gotKey string
	var gotCount int
	tool := &mockStage{name: "tool", execFn: func(_ context.Context, st *RunState) error {
		st.Messages.AppendPending(providers.Message{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "t1", Name: "create_timesheet"}}})
		st.Messages.AppendPending(providers.Message{Role: "tool", ToolCallID: "t1", Content: "created"})
		return nil
	}}
	think := &mockStage{name: "think", execFn: func(_ context.Context, st *RunState) error {
		if st.Iteration == 1 {
			return &providers.MidTurnBudgetError{Err: errors.New("cap")}
		}
		return nil
	}}
	var flushed int
	p := NewPipeline(nil, []Stage{tool, think}, nil, PipelineDeps{
		Config: PipelineConfig{MaxIterations: 3, CheckpointInterval: 5},
		FlushMessages: func(_ context.Context, _ string, msgs []providers.Message) error {
			flushed += len(msgs)
			return nil
		},
		UpdateMetadata: func(_ context.Context, key string, _, _ providers.Usage, msgCount int) error {
			calls++
			gotKey, gotCount = key, msgCount
			return errors.New("save failed") // must only be logged
		},
	})
	state := buildMinimalRunState()
	state.Messages.SetHistory([]providers.Message{{Role: "user", Content: "h1"}, {Role: "assistant", Content: "h2"}})
	historyLen := len(state.Messages.History())
	_, err := p.Run(context.Background(), state)
	var mid *providers.MidTurnBudgetError
	if !errors.As(err, &mid) {
		t.Fatalf("error = %v, want the MidTurnBudgetError (a failed save must not replace it)", err)
	}
	if calls != 1 || gotKey != "test-session" {
		t.Fatalf("UpdateMetadata calls = %d key = %q, want 1 call for test-session", calls, gotKey)
	}
	if want := historyLen + flushed; gotCount != want || flushed == 0 {
		t.Fatalf("msgCount = %d, want history(%d) + flushed(%d) = %d", gotCount, historyLen, flushed, want)
	}
}

// Other iteration errors keep their behaviour: nothing is flushed.
func TestOtherIterationErrorsStillFlushNothing(t *testing.T) {
	flushed, err := runInterrupted(t, errors.New("boom"))
	if err == nil {
		t.Fatal("expected the error")
	}
	if len(flushed) != 0 {
		t.Fatalf("flushed = %+v, want nothing for a non-budget error", flushed)
	}
}
