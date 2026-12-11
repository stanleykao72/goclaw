//go:build integration

package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/pipeline"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/store/pg"
	"github.com/nextlevelbuilder/goclaw/internal/testutil"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// G17: the whole chain, with a REAL session store (PG) and the loop's own
// callbacks, only the CLI binary faked:
//
//	turn 1 stopped mid-way by the quota -> flush + save to DB
//	-> (gateway restart: brand-new store, empty cache)
//	-> turn 2: load history -> real buildMessages -> makeCallLLM -> capped
//	   primary -> claude-cli candidate, COLD -> preamble in the CLI's argv.
//
// The preamble must name the interrupted turn's tool and carry its result and
// the interruption note, and must NOT carry the tool call's arguments.
func TestInterruptedTurnReachesTheNextTurnsColdCLIPreamble(t *testing.T) {
	db := testutil.TestDB(t, "../../migrations")
	// Sessions live under the default (master) tenant: a made-up tenant id has
	// no row in tenants, so the session insert would fail its foreign key.
	ctx := context.Background()
	sessionKey := "agent:finance-agent:lineworks-hub:group:" + uuid.NewString()[:8]
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM sessions WHERE session_key = $1`, sessionKey) })

	// ---- turn 1: runs a write tool, then the quota stops it ----
	loop1 := &Loop{sessions: pg.NewPGSessionStore(db), provider: &stubProvider{}, model: "claude-sonnet-5-5"}
	req1 := &RunRequest{SessionKey: sessionKey, Message: "log 2h on X", Channel: "lineworks-hub"}
	tool := &budgetStopStage{name: "tool", execFn: func(_ context.Context, st *pipeline.RunState) error {
		st.Messages.AppendPending(providers.Message{Role: "assistant", ToolCalls: []providers.ToolCall{
			{ID: "t1", Name: "mcp_odoo_create_timesheet", Arguments: map[string]any{"secret_field": "S3CR3T-ARG"}}}})
		st.Messages.AppendPending(providers.Message{Role: "tool", ToolCallID: "t1", Content: "TIMESHEET-CREATED-4711"})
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
		FlushMessages:  loop1.makeFlushMessages(req1),
		UpdateMetadata: loop1.makeUpdateMetadata(req1),
	})
	st1 := pipeline.NewRunState(&pipeline.RunInput{SessionKey: sessionKey, RunID: "run-1", UserID: "u1"}, nil, "claude-sonnet-5-5", nil)
	if _, err := p.Run(ctx, st1); err == nil {
		t.Fatal("turn 1 should have been stopped by the budget error")
	}

	// ---- turn 2: new process (empty cache), capped primary, cold claude-cli ----
	cli := newFakeCLI(t)
	loop2, fb := fallbackLoop(t, cli, &cappedProvider{})
	loop2.sessions = pg.NewPGSessionStore(db)
	loop2.tools = tools.NewRegistry()
	req2 := &RunRequest{
		SessionKey: sessionKey, Channel: "lineworks-hub", ChannelType: "lineworks", ChatID: "C1", PeerKind: "group",
		UserID: "group:lineworks-hub:C1", SenderID: "lineworks:U1", Message: "did that get booked?", RunID: "run-2",
	}
	history, summary := loop2.makeLoadSessionHistory()(ctx, sessionKey)
	msgs, err := loop2.makeBuildMessages(req2)(ctx, &pipeline.RunInput{
		SessionKey: sessionKey, Message: req2.Message, Channel: req2.Channel, ChannelType: req2.ChannelType,
		ChatID: req2.ChatID, PeerKind: req2.PeerKind, UserID: req2.UserID,
	}, history, summary)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) == 0 {
		t.Fatal("turn 2 loaded no history from the DB: the interrupted turn was not persisted")
	}
	llmCtx := store.WithTenantID(ctx, uuid.New())
	state := &pipeline.RunState{
		Provider: fb, Model: "claude-sonnet-5-5", Ctx: llmCtx,
		Input: &pipeline.RunInput{}, Messages: pipeline.NewMessageBuffer(providers.Message{Role: "system", Content: "sys"}),
	}
	state.Tool.AllowedTools = map[string]bool{"mcp_odoo_create_timesheet": true}
	if _, err := loop2.makeCallLLM(req2, func(AgentEvent) {})(llmCtx, state, providers.ChatRequest{Messages: msgs, Model: "claude-sonnet-5-5"}); err != nil {
		t.Fatalf("turn 2 (degraded to claude-cli): %v", err)
	}

	argv := cli.argv(t, 0)
	if slices.Contains(argv, "--resume") {
		t.Fatalf("turn 2 resumed a warm CLI session; want a cold start: %v", argv)
	}
	prompt := argv[len(argv)-1]
	for _, want := range []string{"mcp_odoo_create_timesheet", "TIMESHEET-CREATED-4711", "[Interrupted]", "log 2h on X", "did that get booked?"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("next turn's preamble lacks %q; prompt: %q", want, prompt)
		}
	}
	if strings.Contains(prompt, "S3CR3T-ARG") || strings.Contains(prompt, "secret_field") {
		t.Fatalf("tool call arguments leaked into the preamble: %q", prompt)
	}
}
