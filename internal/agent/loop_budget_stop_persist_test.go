//go:build integration

package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/pipeline"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store/pg"
	"github.com/nextlevelbuilder/goclaw/internal/testutil"
)

// G13: a turn stopped mid-way by the usage cap must reach the DATABASE, not
// only the in-memory session cache. FlushMessages (makeFlushMessages) only
// appends to the cache; the DB write is sessions.Save, which the normal path
// reaches through FinalizeStage -> UpdateMetadata. An iteration error skips
// FinalizeStage, so persistOnBudgetStop must call UpdateMetadata itself.
//
// The proof reads the session back through a brand-new store (empty cache),
// i.e. what a gateway restart or another replica would see.

type budgetStopStage struct {
	name   string
	execFn func(ctx context.Context, st *pipeline.RunState) error
}

func (s *budgetStopStage) Name() string { return s.name }
func (s *budgetStopStage) Execute(ctx context.Context, st *pipeline.RunState) error {
	return s.execFn(ctx, st)
}

func TestMidTurnBudgetStopReachesDB(t *testing.T) {
	db := testutil.TestDB(t, "../../migrations")
	ctx := context.Background()
	sessionKey := "agent:budget-stop-" + uuid.NewString()[:8] + ":test:direct:u1"
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM sessions WHERE session_key = $1`, sessionKey) })

	sessions := pg.NewPGSessionStore(db)
	loop := &Loop{sessions: sessions, provider: &stubProvider{}, model: "stub-model"}
	req := &RunRequest{SessionKey: sessionKey, Message: "log my timesheet", Channel: "test"}

	tool := &budgetStopStage{name: "tool", execFn: func(_ context.Context, st *pipeline.RunState) error {
		st.Messages.AppendPending(providers.Message{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "t1", Name: "create_timesheet"}}})
		st.Messages.AppendPending(providers.Message{Role: "tool", ToolCallID: "t1", Content: "timesheet created"})
		return nil
	}}
	think := &budgetStopStage{name: "think", execFn: func(_ context.Context, st *pipeline.RunState) error {
		if st.Iteration == 1 {
			return &providers.MidTurnBudgetError{Err: errors.New("cap")}
		}
		return nil
	}}
	p := pipeline.NewPipeline(nil, []pipeline.Stage{tool, think}, nil, pipeline.PipelineDeps{
		Config:         pipeline.PipelineConfig{MaxIterations: 3, CheckpointInterval: 5},
		FlushMessages:  loop.makeFlushMessages(req),
		UpdateMetadata: loop.makeUpdateMetadata(req),
	})
	state := pipeline.NewRunState(&pipeline.RunInput{SessionKey: sessionKey, RunID: "run-1", UserID: "u1"}, nil, "stub-model", nil)

	_, err := p.Run(ctx, state)
	var mid *providers.MidTurnBudgetError
	if !errors.As(err, &mid) {
		t.Fatalf("error = %v, want the MidTurnBudgetError to still be returned", err)
	}

	// Fresh store: empty cache, so everything it returns came from the DB.
	history := pg.NewPGSessionStore(db).GetHistory(ctx, sessionKey)
	var sawUser, sawCall, sawResult, sawNote bool
	for _, m := range history {
		switch {
		case m.Role == "user" && m.Content == "log my timesheet":
			sawUser = true
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			sawCall = true
		case m.Role == "tool" && m.Content == "timesheet created":
			sawResult = true
		case m.Role == "assistant" && strings.Contains(m.Content, "[Interrupted]"):
			sawNote = true
		}
	}
	if !sawUser || !sawCall || !sawResult || !sawNote {
		t.Fatalf("DB history = %+v; want user=%v call=%v result=%v note=%v all true", history, sawUser, sawCall, sawResult, sawNote)
	}
}
