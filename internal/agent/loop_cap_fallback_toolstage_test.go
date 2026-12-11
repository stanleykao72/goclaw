package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/pipeline"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// G16: the "tools already ran this turn" flag the cap fallback relies on is
// derived from state.Tool.TotalToolCalls. Earlier tests set that counter by hand;
// here the REAL ToolStage increments it while a real pipeline runs, and the next
// iteration's LLM call (makeCallLLM through the cap-fallback provider) must see it:
// the quota refusal then stops the turn instead of degrading to claude-cli.
func TestRealToolStageMarksTheTurnSoCapFallbackDoesNotDegrade(t *testing.T) {
	cli := newFakeCLI(t)
	l, fb := fallbackLoop(t, cli, &cappedProvider{})
	req := &RunRequest{
		SessionKey: "agent:finance-agent:lineworks-hub:group:C1", Channel: "lineworks-hub", ChannelType: "lineworks",
		ChatID: "C1", PeerKind: "group", UserID: "group:lineworks-hub:C1", SenderID: "lineworks:U1",
		RunID: "run-" + uuid.NewString(),
	}
	ctx := store.WithTenantID(context.Background(), uuid.New())

	deps := pipeline.PipelineDeps{
		Config: pipeline.PipelineConfig{MaxIterations: 3},
		ExecuteToolCall: func(_ context.Context, st *pipeline.RunState, tc providers.ToolCall) ([]providers.Message, error) {
			return []providers.Message{{Role: "tool", ToolCallID: tc.ID, Content: "created"}}, nil
		},
	}
	toolStage := pipeline.NewToolStage(&deps)

	var llmErr error
	think := &budgetStopStageNoTag{name: "think", execFn: func(c context.Context, st *pipeline.RunState) error {
		if st.Iteration == 0 {
			// The model asks for a tool; the real ToolStage runs next.
			st.Think.LastResponse = &providers.ChatResponse{ToolCalls: []providers.ToolCall{{ID: "t1", Name: "mcp_odoo_create_timesheet"}}}
			return nil
		}
		st.Think.LastResponse = nil
		_, llmErr = l.makeCallLLM(req, func(AgentEvent) {})(c, st, providers.ChatRequest{
			Messages: []providers.Message{{Role: "system", Content: "s"}, {Role: "user", Content: "log 2h"}},
			Model:    "claude-sonnet-5-5",
		})
		return llmErr
	}}
	p := pipeline.NewPipeline(nil, []pipeline.Stage{think, toolStage}, nil, deps)
	state := pipeline.NewRunState(&pipeline.RunInput{SessionKey: req.SessionKey, RunID: req.RunID}, nil, "claude-sonnet-5-5", nil)
	state.Provider = fb
	state.Ctx = ctx
	state.Tool.AllowedTools = map[string]bool{"mcp_odoo_create_timesheet": true}

	_, err := p.Run(ctx, state)
	if state.Tool.TotalToolCalls != 1 {
		t.Fatalf("TotalToolCalls = %d after the real ToolStage, want 1 (err=%v)", state.Tool.TotalToolCalls, err)
	}
	var mid *providers.MidTurnBudgetError
	if !errors.As(err, &mid) {
		t.Fatalf("error = %v, want *MidTurnBudgetError after a real tool ran", err)
	}
	if _, statErr := os.Stat(filepath.Join(cli.dir, "args-0")); statErr == nil {
		t.Fatal("claude-cli ran although a real tool had already executed this turn")
	}
}

type budgetStopStageNoTag struct {
	name   string
	execFn func(ctx context.Context, st *pipeline.RunState) error
}

func (s *budgetStopStageNoTag) Name() string { return s.name }
func (s *budgetStopStageNoTag) Execute(ctx context.Context, st *pipeline.RunState) error {
	return s.execFn(ctx, st)
}
