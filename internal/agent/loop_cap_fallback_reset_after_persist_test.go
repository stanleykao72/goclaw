package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/pipeline"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// G20: the capfb CLI session must be cleared AFTER the interrupted turn is
// saved, not only when the provider returns the budget error. Same-session runs
// may overlap (a group allows 3): a run B that starts between the provider's
// reset and the save cold-starts WITHOUT the interrupted turn and leaves a warm
// session behind, and the next turn would --resume it and never see that turn.
// The pipeline therefore resets once more after the save (AfterBudgetStop).
func TestCapFallbackSessionIsClearedAgainAfterTheInterruptedTurnIsSaved(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cli := newFakeCLI(t)
	l, fb := fallbackLoop(t, cli, &cappedProvider{})
	l.sessions = &recordingSessionStore{nopSessionStore: &nopSessionStore{}}
	rec := l.sessions.(*recordingSessionStore)

	req := &RunRequest{
		SessionKey: "agent:finance-agent:lineworks-hub:group:C1", Channel: "lineworks-hub", ChannelType: "lineworks",
		ChatID: "C1", PeerKind: "group", UserID: "group:lineworks-hub:C1", SenderID: "lineworks:U1",
		Message: "log 2h on X", RunID: "run-A",
	}
	ctx := store.WithTenantID(context.Background(), uuid.New())
	realFlush := l.makeFlushMessages(req)

	// Run B: a different run of the same session, degraded to claude-cli, that
	// finishes between A's provider-side reset and A's save. It cold-starts
	// without A's turn and the CLI leaves a warm .jsonl behind.
	runB := func() {
		runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U2"}, []providers.Message{
			{Role: "system", Content: "s"}, {Role: "user", Content: "unrelated question from B"},
		})
		warmCapfbSessions(t, cli, home, cli.argv(t, 0))
	}

	tool := &budgetStopStageNoTag{name: "tool", execFn: func(_ context.Context, st *pipeline.RunState) error {
		st.Messages.AppendPending(providers.Message{Role: "user", Content: req.Message})
		st.Messages.AppendPending(providers.Message{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "t1", Name: "mcp_odoo_create_timesheet", Arguments: map[string]any{"secret_field": "S3CR3T-ARG"}}}})
		st.Messages.AppendPending(providers.Message{Role: "tool", ToolCallID: "t1", Content: "TIMESHEET-CREATED-4711"})
		st.Tool.TotalToolCalls = 1
		return nil
	}}
	think := &budgetStopStageNoTag{name: "think", execFn: func(c context.Context, st *pipeline.RunState) error {
		if st.Iteration == 0 {
			return nil
		}
		_, err := l.makeCallLLM(req, func(AgentEvent) {})(c, st, providers.ChatRequest{
			Messages: []providers.Message{{Role: "system", Content: "s"}, {Role: "user", Content: req.Message}}, Model: "claude-sonnet-5-5"})
		return err
	}}
	// The order is what makes the second reset effective: it must come after the
	// save (and the flush), so record the calls.
	var order []string
	realUpdate := l.makeUpdateMetadata(req)
	realAfter := l.makeAfterBudgetStop()
	deps := pipeline.PipelineDeps{
		Config: pipeline.PipelineConfig{MaxIterations: 3, CheckpointInterval: 5},
		FlushMessages: func(c context.Context, key string, msgs []providers.Message) error {
			order = append(order, "flush")
			runB() // lands after the provider's reset, before A's save completes
			return realFlush(c, key, msgs)
		},
		UpdateMetadata: func(c context.Context, key string, u, lu providers.Usage, n int) error {
			order = append(order, "save")
			return realUpdate(c, key, u, lu, n)
		},
		AfterBudgetStop: func(c context.Context, st *pipeline.RunState) {
			order = append(order, "reset")
			realAfter(c, st)
		},
	}
	p := pipeline.NewPipeline(nil, []pipeline.Stage{tool, think}, nil, deps)
	state := pipeline.NewRunState(&pipeline.RunInput{SessionKey: req.SessionKey, RunID: req.RunID}, nil, "claude-sonnet-5-5", nil)
	state.Provider = fb
	state.Ctx = ctx
	state.Tool.AllowedTools = map[string]bool{"mcp_odoo_create_timesheet": true}

	_, err := p.Run(ctx, state)
	var mid *providers.MidTurnBudgetError
	if !errors.As(err, &mid) {
		t.Fatalf("error = %v, want the MidTurnBudgetError", err)
	}

	if got := strings.Join(order, ","); got != "flush,save,reset" {
		t.Fatalf("call order = %s, want flush,save,reset (the reset must follow the save)", got)
	}

	// Next turn: history = what A saved + the new question. It must be cold.
	next := append([]providers.Message{{Role: "system", Content: "s"}}, rec.added...)
	next = append(next, providers.Message{Role: "user", Content: "did that get booked?"})
	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, next)
	argv := cli.argv(t, 1)
	if slices.Contains(argv, "--resume") {
		t.Fatalf("the capfb session was warm (run B's leftover) and would hide the interrupted turn: %v", argv)
	}
	prompt := argv[len(argv)-1]
	for _, want := range []string{"mcp_odoo_create_timesheet", "TIMESHEET-CREATED-4711", "[Interrupted]"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("next turn's cold preamble lacks %q; tail: %q", want, prompt[max(0, len(prompt)-250):])
		}
	}
	if strings.Contains(prompt, "S3CR3T-ARG") {
		t.Fatal("tool call arguments must not be replayed")
	}
}

// The loop's real dependency wiring must hand the pipeline the budget-stop hooks
// (a hand-built PipelineDeps in a test would not notice a missing line).
func TestBuildPipelineDepsWiresTheBudgetStopHooks(t *testing.T) {
	l := &Loop{id: "a", agentUUID: uuid.New(), provider: &stubProvider{}, model: "m", sessions: &nopSessionStore{}}
	deps := l.buildPipelineDeps(&RunRequest{SessionKey: "k", RunID: "r"}, nil)
	if deps.FlushMessages == nil || deps.UpdateMetadata == nil || deps.AfterBudgetStop == nil {
		t.Fatalf("FlushMessages=%v UpdateMetadata=%v AfterBudgetStop=%v, want all wired",
			deps.FlushMessages != nil, deps.UpdateMetadata != nil, deps.AfterBudgetStop != nil)
	}
}

// warmCapfbSessions writes the .jsonl the real CLI would leave for every capfb
// work dir under cli.workBase, making those sessions warm.
func warmCapfbSessions(t *testing.T, cli *fakeCLI, home string, argv []string) {
	t.Helper()
	sid := argv[slices.Index(argv, "--session-id")+1]
	_ = filepath.WalkDir(cli.workBase, func(path string, d os.DirEntry, err error) error {
		if err == nil && d != nil && !d.IsDir() && d.Name() == "CLAUDE.md" {
			resolved, _ := filepath.EvalSymlinks(filepath.Dir(path))
			proj := filepath.Join(home, ".claude", "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(resolved, "-"))
			_ = os.MkdirAll(proj, 0o755)
			_ = os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte("{}\n"), 0o644)
		}
		return nil
	})
}
