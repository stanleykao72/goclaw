package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	"github.com/nextlevelbuilder/goclaw/internal/pipeline"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/usage/caps"
)

// Spec: gateway-api-cost-controls > "Exhausted limit falls back to claude-cli"
// (change gateway-native-api-agents, task 2.3, proofs a/b/c).
//
// The native loop's makeCallLLM runs with a ModelFallbackProvider whose primary
// (the Anthropic API) refuses with a cap error and whose candidate is the REAL
// ClaudeCLIProvider pointed at a fake `claude` executable. The fake records
// its argv and the per-session MCP bridge config the provider wrote, so the
// tests can check what the CLI would have been told and what the bridge would
// verify.

const cliTestGatewayToken = "test-gateway-token-not-a-secret"

// cappedProvider stands in for the Anthropic provider once the monthly limit
// is used up: the reservation hook of the real loop would return this error;
// here the provider itself returns it, which reaches runOrdered identically.
type cappedProvider struct{ calls int }

func (p *cappedProvider) Chat(context.Context, providers.ChatRequest) (*providers.ChatResponse, error) {
	p.calls++
	return nil, fmt.Errorf("reserve usage: %w", caps.ErrCapExceeded)
}
func (p *cappedProvider) ChatStream(ctx context.Context, r providers.ChatRequest, _ func(providers.StreamChunk)) (*providers.ChatResponse, error) {
	return p.Chat(ctx, r)
}
func (p *cappedProvider) DefaultModel() string { return "claude-sonnet-5-5" }
func (p *cappedProvider) Name() string         { return "anthropic-api" }

type fakeCLI struct {
	dir      string
	cliPath  string
	workBase string // base dir the provider keeps per-session work dirs in
}

// newFakeCLI writes a stand-in `claude`: it records argv (one per line) and
// copies the --mcp-config file, then prints a valid result event.
func newFakeCLI(t *testing.T) *fakeCLI {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
n=$(ls "$FAKECLI_OUT" | grep -c '^args-')
printf '%s\0' "$@" > "$FAKECLI_OUT/args-$n"
prev=""
for a in "$@"; do
  if [ "$prev" = "--mcp-config" ]; then cp "$a" "$FAKECLI_OUT/mcp-$n.json"; fi
  prev="$a"
done
echo '{"type":"result","subtype":"success","is_error":false,"result":"fallback-answer","usage":{"input_tokens":1,"output_tokens":1}}'
`
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKECLI_OUT", dir)
	// The provider writes per-session MCP configs under the data dir; keep it
	// out of the real home directory.
	t.Setenv("GOCLAW_DATA_DIR", filepath.Join(t.TempDir(), "data"))
	return &fakeCLI{dir: dir, cliPath: path}
}

func (f *fakeCLI) argv(t *testing.T, n int) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, fmt.Sprintf("args-%d", n)))
	if err != nil {
		t.Fatalf("fake claude run %d did not happen: %v", n, err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}

// bridgeHeaders returns the decoded headers of the goclaw-bridge entry written
// for run n.
func (f *fakeCLI) bridgeHeaders(t *testing.T, n int) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, fmt.Sprintf("mcp-%d.json", n)))
	if err != nil {
		t.Fatalf("no MCP config recorded for run %d: %v", n, err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	h := cfg.MCPServers["goclaw-bridge"].Headers
	if h == nil {
		t.Fatalf("MCP config run %d has no goclaw-bridge headers", n)
	}
	out := map[string]string{}
	for k, v := range h {
		out[k] = providers.DecodeBridgeHeaderValue(v)
	}
	return out
}

// fallbackLoop wires the native loop's call-LLM step to [capped primary,
// real ClaudeCLIProvider candidate].
func fallbackLoop(t *testing.T, cli *fakeCLI, primary *cappedProvider) (*Loop, *providers.ModelFallbackProvider) {
	t.Helper()
	cli.workBase = t.TempDir()
	cliProv := providers.NewClaudeCLIProvider(cli.cliPath,
		providers.WithClaudeCLIWorkDir(cli.workBase),
		providers.WithClaudeCLIMCPConfigData(&providers.MCPConfigData{
			GatewayAddr: "127.0.0.1:1", GatewayToken: cliTestGatewayToken,
		}),
	)
	fb := providers.NewModelFallbackProvider(
		providers.FallbackCandidate{ProviderName: "anthropic-api", Model: "claude-sonnet-5-5", Provider: primary},
		[]providers.FallbackCandidate{{ProviderName: "claude-cli", Model: "sonnet", Provider: cliProv}},
		0, true)
	fb.SetBudgetRefusal("t", testAgentKey(), func(err error) bool {
		return errors.Is(err, caps.ErrCapExceeded) || errors.Is(err, caps.ErrPricingUnknown)
	})
	l := &Loop{id: "finance-agent", agentUUID: uuid.New(), provider: fb, model: "claude-sonnet-5-5"}
	return l, fb
}

type lwTurn struct {
	sender  string
	message string
}

// runFallbackTurn calls makeCallLLM exactly as the pipeline does for one model
// call of a LINE WORKS group turn.
func runFallbackTurn(t *testing.T, l *Loop, fb *providers.ModelFallbackProvider, turn lwTurn, msgs []providers.Message) *providers.ChatResponse {
	t.Helper()
	resp, err := tryFallbackTurn(l, fb, turn, msgs)
	if err != nil {
		t.Fatalf("makeCallLLM with cap-refused primary: %v", err)
	}
	return resp
}

func tryFallbackTurn(l *Loop, fb *providers.ModelFallbackProvider, turn lwTurn, msgs []providers.Message) (*providers.ChatResponse, error) {
	req := &RunRequest{
		SessionKey:  "agent:finance-agent:lineworks-hub:group:C1",
		Channel:     "lineworks-hub",
		ChannelType: "lineworks",
		ChatID:      "C1",
		PeerKind:    "group",
		UserID:      "group:lineworks-hub:C1",
		SenderID:    turn.sender,
		RunID:       "run-" + uuid.NewString(),
	}
	ctx := store.WithTenantID(context.Background(), uuid.New())
	state := &pipeline.RunState{
		Provider: fb, Model: "claude-sonnet-5-5", Ctx: ctx,
		Input: &pipeline.RunInput{}, Messages: pipeline.NewMessageBuffer(providers.Message{Role: "system", Content: "sys"}),
	}
	state.Tool.AllowedTools = map[string]bool{"read_file": true, "mcp_odoo_search": true}
	return l.makeCallLLM(req, func(AgentEvent) {})(ctx, state, providers.ChatRequest{Messages: msgs, Model: "claude-sonnet-5-5"})
}

// (a) The reply answers the CURRENT message and the CLI gets the earlier
// conversation (cold session seeded with the replayed turns), whether the cap
// refusal hits the first model call of a turn or a later call after tool rounds.
func TestCapFallbackClaudeCLIConversationIsComplete(t *testing.T) {
	history := []providers.Message{
		{Role: "system", Content: "You are the finance assistant."},
		{Role: "user", Content: "上個月的應付帳款總額是多少?"},
		{Role: "assistant", Content: "上個月應付帳款總額為 1,234,567 元。"},
		{Role: "user", Content: "那其中逾期的有幾筆?"},
	}
	midTurn := append(append([]providers.Message{}, history...),
		providers.Message{Role: "assistant", Content: "", ToolCalls: []providers.ToolCall{{ID: "t1", Name: "mcp_odoo_search", Arguments: map[string]any{}}}},
		providers.Message{Role: "tool", ToolCallID: "t1", Content: "3 rows overdue"},
	)
	// G3: after tool rounds the turn ends instead of switching source; the CLI
	// must not run (a warm --resume would receive only the last user message and
	// could execute the same write tools again through the bridge).
	t.Run("after_tool_rounds_ends_turn", func(t *testing.T) {
		cli := newFakeCLI(t)
		primary := &cappedProvider{}
		l, fb := fallbackLoop(t, cli, primary)
		_, err := tryFallbackTurn(l, fb, lwTurn{sender: "lineworks:U1"}, midTurn)
		var mid *providers.MidTurnBudgetError
		if !errors.As(err, &mid) {
			t.Fatalf("error = %v, want *MidTurnBudgetError", err)
		}
		if primary.calls != 1 {
			t.Fatalf("primary calls = %d, want 1", primary.calls)
		}
		if _, statErr := os.Stat(filepath.Join(cli.dir, "args-0")); statErr == nil {
			t.Fatal("claude-cli ran after a mid-turn cap refusal")
		}
	})
	for name, msgs := range map[string][]providers.Message{"first_call_of_turn": history} {
		t.Run(name, func(t *testing.T) {
			cli := newFakeCLI(t)
			primary := &cappedProvider{}
			l, fb := fallbackLoop(t, cli, primary)
			resp := runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, msgs)

			if resp.Content != "fallback-answer" {
				t.Fatalf("reply = %q, want the claude-cli answer", resp.Content)
			}
			if primary.calls != 1 {
				t.Fatalf("primary calls = %d, want exactly 1 (refused once)", primary.calls)
			}
			argv := cli.argv(t, 0)
			prompt := argv[len(argv)-1] // message follows "--"
			if argv[len(argv)-2] != "--" {
				t.Fatalf("prompt is not the trailing positional: %q", argv)
			}
			if !strings.HasSuffix(prompt, "那其中逾期的有幾筆?") {
				t.Fatalf("CLI was not asked the current message; prompt tail: %q", prompt[max(0, len(prompt)-60):])
			}
			for _, want := range []string{"上個月的應付帳款總額是多少?", "1,234,567"} {
				if !strings.Contains(prompt, want) {
					t.Fatalf("earlier conversation %q missing from what the CLI received", want)
				}
			}
			if i := slices.Index(argv, "--model"); i < 0 || argv[i+1] != "sonnet" {
				t.Fatalf("CLI model not sonnet: %v", argv)
			}
		})
	}
}

// (b) Tools reach the CLI only through the bridge, and the bridge context the
// fallback writes carries a VERIFIED sender: two members of the same group each
// get their own identity (hence their own credentials), and a header altered
// after signing does not verify.
func TestCapFallbackClaudeCLIBridgeKeepsSenderIdentity(t *testing.T) {
	cli := newFakeCLI(t)
	l, fb := fallbackLoop(t, cli, &cappedProvider{})
	msgs := []providers.Message{{Role: "system", Content: "s"}, {Role: "user", Content: "查我的請假餘額"}}

	for i, sender := range []string{"lineworks:U1", "lineworks:U2"} {
		runFallbackTurn(t, l, fb, lwTurn{sender: sender}, msgs)
		h := cli.bridgeHeaders(t, i)
		fields := providers.BridgeSigFields{
			AgentID: h["X-Agent-ID"], UserID: h["X-User-ID"], Channel: h["X-Channel"], ChatID: h["X-Chat-ID"],
			PeerKind: h["X-Peer-Kind"], Workspace: h["X-Workspace"], TenantID: h["X-Tenant-ID"],
			LocalKey: h["X-Local-Key"], SessionKey: h["X-Session-Key"],
			ChannelType: h["X-Channel-Type"], SenderID: h["X-Sender-ID"],
		}
		verdict := providers.VerifyBridgeFields(cliTestGatewayToken, fields, h["X-Bridge-Sig"])
		if !verdict.OK || !verdict.SenderVerified {
			t.Fatalf("member %s: bridge verdict %+v, want OK with sender verified", sender, verdict)
		}
		if got := mcpbridge.ResolveActorUserID(fields.UserID, fields.SenderID, fields.PeerKind, fields.ChannelType); got != sender {
			t.Fatalf("member %s: bridge resolves actor %q, want the sender's own identity", sender, got)
		}
		// Forged sender after signing must not verify.
		forged := fields
		forged.SenderID = "lineworks:UX"
		if v := providers.VerifyBridgeFields(cliTestGatewayToken, forged, h["X-Bridge-Sig"]); v.OK {
			t.Fatalf("a sender swapped after signing still verified: %+v", v)
		}
	}
}

// (c) The CLI's own tools stay blocked in the fallback exactly as for a primary
// claude-cli agent, so the only tool surface is the bridge (checked against the
// native ceiling in internal/mcp).
func TestCapFallbackClaudeCLINativeToolsStayBlocked(t *testing.T) {
	cli := newFakeCLI(t)
	l, fb := fallbackLoop(t, cli, &cappedProvider{})
	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"},
		[]providers.Message{{Role: "system", Content: "s"}, {Role: "user", Content: "hi"}})

	argv := cli.argv(t, 0)
	i := slices.Index(argv, "--disallowedTools")
	if i < 0 {
		t.Fatalf("fallback run has no --disallowedTools: %v", argv)
	}
	blocked := strings.Split(argv[i+1], ",")
	for _, tool := range []string{"Bash", "Edit", "Write", "Read", "WebFetch", "WebSearch", "Glob", "Grep", "TodoWrite", "NotebookEdit"} {
		if !slices.Contains(blocked, tool) {
			t.Errorf("CLI native tool %s is not blocked in the fallback run (blocked: %v)", tool, blocked)
		}
	}
	if slices.Contains(argv, "--allowedTools") {
		t.Errorf("fallback run widens the surface with --allowedTools: %v", argv)
	}
}

// Characterization of the warm-session case (proof a, limit of what the spec
// promises: "the conversation context available to claude-cli"). When the CLI
// already has a session file for this session key it is resumed and receives
// ONLY the current message; turns that were answered on the API path are not
// replayed into it. The test pins that behaviour so a change is noticed; it is
// the reason the report flags a context gap for pre-existing sessions.
func TestCapFallbackClaudeCLIWarmSessionResumesAndSendsOnlyCurrentMessage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cli := newFakeCLI(t)
	l, fb := fallbackLoop(t, cli, &cappedProvider{})
	msgs := []providers.Message{
		{Role: "system", Content: "s"},
		{Role: "user", Content: "API-era question one"},
		{Role: "assistant", Content: "API-era answer one"},
		{Role: "user", Content: "current question"},
	}

	// Cold run: learn the session id and work dir the provider derives.
	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, msgs)
	cold := cli.argv(t, 0)
	sid := cold[slices.Index(cold, "--session-id")+1]
	if !strings.Contains(cold[len(cold)-1], "API-era answer one") {
		t.Fatalf("cold run should replay prior turns; prompt: %q", cold[len(cold)-1])
	}

	// Simulate the CLI having written its session file, then run again.
	// The provider wrote CLAUDE.md into its per-session work dir under the
	// per-test base; the CLI would keep its session file under ~/.claude/projects
	// keyed by that dir's resolved path.
	var created int
	_ = filepath.WalkDir(cli.workBase, func(path string, d os.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		if !d.IsDir() && d.Name() == "CLAUDE.md" {
			dir := filepath.Dir(path)
			resolved, rerr := filepath.EvalSymlinks(dir)
			if rerr != nil {
				resolved = dir
			}
			enc := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(resolved, "-")
			projDir := filepath.Join(home, ".claude", "projects", enc)
			if os.MkdirAll(projDir, 0o755) == nil && os.WriteFile(filepath.Join(projDir, sid+".jsonl"), []byte("{}\n"), 0o644) == nil {
				created++
			}
		}
		return nil
	})
	if created == 0 {
		t.Skip("could not locate the CLI work dir to simulate a warm session") // reported as skipped, never silent
	}
	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, msgs)
	warm := cli.argv(t, 1)
	if !slices.Contains(warm, "--resume") {
		t.Fatalf("warm run does not resume the CLI session: %v", warm)
	}
	if got := warm[len(warm)-1]; got != "current question" {
		t.Fatalf("warm run prompt = %q, want only the current message", got)
	}
}

// After /reset (ResetCLISession with the plain key, as /reset, sessions.reset
// and stateless cron call it), the next cap-fallback turn must be a COLD CLI
// session and must not carry anything from before the reset.
func TestCapFallbackAfterResetIsColdWithoutOldContext(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cli := newFakeCLI(t)
	l, fb := fallbackLoop(t, cli, &cappedProvider{})
	old := []providers.Message{
		{Role: "system", Content: "s"},
		{Role: "user", Content: "OLD-PRE-RESET-QUESTION"},
		{Role: "assistant", Content: "OLD-PRE-RESET-ANSWER"},
		{Role: "user", Content: "q1"},
	}
	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, old)
	sid := cli.argv(t, 0)[slices.Index(cli.argv(t, 0), "--session-id")+1]

	// The CLI wrote its session file for the capfb session.
	_ = filepath.WalkDir(cli.workBase, func(path string, d os.DirEntry, err error) error {
		if err == nil && d != nil && !d.IsDir() && d.Name() == "CLAUDE.md" {
			resolved, _ := filepath.EvalSymlinks(filepath.Dir(path))
			proj := filepath.Join(home, ".claude", "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(resolved, "-"))
			_ = os.MkdirAll(proj, 0o755)
			_ = os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte("{}\n"), 0o644)
		}
		return nil
	})

	providers.ResetCLISession(cli.workBase, "agent:finance-agent:lineworks-hub:group:C1")

	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, []providers.Message{
		{Role: "system", Content: "s"}, {Role: "user", Content: "fresh question"},
	})
	argv := cli.argv(t, 1)
	if slices.Contains(argv, "--resume") {
		t.Fatalf("after reset the cap-fallback CLI session was resumed: %v", argv)
	}
	if got := argv[len(argv)-1]; strings.Contains(got, "OLD-PRE-RESET") || got != "fresh question" {
		t.Fatalf("prompt after reset = %q, want only the fresh question", got)
	}
}

// G5: the ":capfb-YYYY-MM" marker selects the CLI's own session (UUID, work
// dir, mcp-config dir) only. The signed X-Session-Key the bridge hands to the
// tool layer (sandbox key, rate limit, subagent origin) stays the loop's key.
func TestCapFallbackSuffixDoesNotLeakIntoBridgeSessionKey(t *testing.T) {
	cli := newFakeCLI(t)
	l, fb := fallbackLoop(t, cli, &cappedProvider{})
	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, []providers.Message{
		{Role: "system", Content: "s"}, {Role: "user", Content: "q"},
	})
	const key = "agent:finance-agent:lineworks-hub:group:C1"
	if got := cli.bridgeHeaders(t, 0)["X-Session-Key"]; got != key {
		t.Fatalf("X-Session-Key = %q, want the loop's key %q", got, key)
	}
	argv := cli.argv(t, 0)
	sid := argv[slices.Index(argv, "--session-id")+1]
	if sid != uuid.NewSHA1(uuid.NameSpaceDNS, []byte(key+":capfb-"+time.Now().UTC().Format("2006-01"))).String() {
		t.Fatalf("CLI session id %s is not derived from key+capfb suffix", sid)
	}
}

var testAgentSeq atomic.Int64

// testAgentKey returns a unique agent key so the process-wide monthly sticky
// degrade state of one test cannot leak into another.
func testAgentKey() string { return fmt.Sprintf("finance-agent-%d", testAgentSeq.Add(1)) }

// G9: the loop tells the provider that tools already ran this turn. Scanning
// message roles is not enough: after tool rounds the loop itself appends
// role=user messages inside the same turn (tool-loop warning, read-only streak
// warning, user follow-up, last-iteration nudge), which made the tail look like
// a turn start and let the cap-exempt claude-cli re-run write tools.
func TestCapFallbackAfterToolsRanStaysOffClaudeCLIEvenWithInjectedUserMessage(t *testing.T) {
	base := []providers.Message{
		{Role: "system", Content: "s"},
		{Role: "user", Content: "log 2h on X"},
		{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "t1", Name: "mcp_odoo_create_timesheet"}}},
		{Role: "tool", ToolCallID: "t1", Content: "created"},
	}
	for name, injected := range map[string]string{
		"tool_loop_warning":        "[System] You appear to be repeating the same tool call.",
		"read_only_streak_warning": "[System] Several read-only calls in a row; act or answer.",
		"user_follow_up":           "also add a note",
		"last_iteration_nudge":     "[System] This is your final iteration; answer now.",
	} {
		t.Run(name, func(t *testing.T) {
			cli := newFakeCLI(t)
			l, fb := fallbackLoop(t, cli, &cappedProvider{})
			msgs := append(append([]providers.Message{}, base...), providers.Message{Role: "user", Content: injected})
			_, err := tryFallbackTurnAfterTools(l, fb, lwTurn{sender: "lineworks:U1"}, msgs, 1)
			var mid *providers.MidTurnBudgetError
			if !errors.As(err, &mid) {
				t.Fatalf("error = %v, want *MidTurnBudgetError", err)
			}
			if _, statErr := os.Stat(filepath.Join(cli.dir, "args-0")); statErr == nil {
				t.Fatal("claude-cli ran although tools had already executed this turn")
			}
		})
	}
}

func tryFallbackTurnAfterTools(l *Loop, fb *providers.ModelFallbackProvider, turn lwTurn, msgs []providers.Message, toolCalls int) (*providers.ChatResponse, error) {
	req := &RunRequest{
		SessionKey: "agent:finance-agent:lineworks-hub:group:C1", Channel: "lineworks-hub", ChannelType: "lineworks",
		ChatID: "C1", PeerKind: "group", UserID: "group:lineworks-hub:C1", SenderID: turn.sender,
		RunID: "run-" + uuid.NewString(),
	}
	ctx := store.WithTenantID(context.Background(), uuid.New())
	state := &pipeline.RunState{
		Provider: fb, Model: "claude-sonnet-5-5", Ctx: ctx,
		Input: &pipeline.RunInput{}, Messages: pipeline.NewMessageBuffer(providers.Message{Role: "system", Content: "sys"}),
	}
	state.Tool.AllowedTools = map[string]bool{"read_file": true, "mcp_odoo_search": true}
	state.Tool.TotalToolCalls = toolCalls
	return l.makeCallLLM(req, func(AgentEvent) {})(ctx, state, providers.ChatRequest{Messages: msgs, Model: "claude-sonnet-5-5"})
}

// G12: after a mid-turn quota stop the session holds the interrupted turn (user
// message, assistant tool call, tool result, interruption note). The next turn
// degrades to claude-cli; its COLD session must be seeded with that, so the CLI
// knows what already ran and does not redo it.
func TestCapFallbackColdSessionAfterInterruptedTurnSeesTheToolResult(t *testing.T) {
	cli := newFakeCLI(t)
	l, fb := fallbackLoop(t, cli, &cappedProvider{})
	history := []providers.Message{
		{Role: "system", Content: "s"},
		{Role: "user", Content: "log 2h on X"},
		{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "t1", Name: "mcp_odoo_create_timesheet"}}},
		{Role: "tool", ToolCallID: "t1", Content: "TIMESHEET-CREATED-4711"},
		{Role: "assistant", Content: "[Interrupted] This turn was cut off because the monthly usage quota ran out."},
		{Role: "user", Content: "did that get booked?"},
	}
	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, history)
	argv := cli.argv(t, 0)
	prompt := argv[len(argv)-1]
	for _, want := range []string{"TIMESHEET-CREATED-4711", "[Interrupted]", "did that get booked?"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt for the cold capfb session lacks %q; tail: %q", want, prompt[max(0, len(prompt)-200):])
		}
	}
}

// A WARM capfb session resumes the CLI's own conversation and receives only the
// last user message, so it cannot see a turn that was interrupted on the API
// side. Ruling (controller, option A): the mid-turn stop also clears the current
// month's capfb CLI session, so the next degraded turn is cold and carries the
// replayed history including the interrupted turn's tool call and result.
func TestCapFallbackWarmSessionAfterInterruptedTurnSeesTheToolResult(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cli := newFakeCLI(t)
	l, fb := fallbackLoop(t, cli, &cappedProvider{})
	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, []providers.Message{
		{Role: "system", Content: "s"}, {Role: "user", Content: "hello"},
	})
	sid := cli.argv(t, 0)[slices.Index(cli.argv(t, 0), "--session-id")+1]
	// The CLI wrote its session file: the capfb session is now warm.
	_ = filepath.WalkDir(cli.workBase, func(path string, d os.DirEntry, err error) error {
		if err == nil && d != nil && !d.IsDir() && d.Name() == "CLAUDE.md" {
			resolved, _ := filepath.EvalSymlinks(filepath.Dir(path))
			proj := filepath.Join(home, ".claude", "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(resolved, "-"))
			_ = os.MkdirAll(proj, 0o755)
			_ = os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte("{}\n"), 0o644)
		}
		return nil
	})

	// A turn that started on the API runs a write tool, then the cap stops it.
	midTurn := []providers.Message{
		{Role: "system", Content: "s"},
		{Role: "user", Content: "log 2h on X"},
		{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "t1", Name: "mcp_odoo_create_timesheet", Arguments: map[string]any{"secret_field": "S3CR3T-ARG"}}}},
		{Role: "tool", ToolCallID: "t1", Content: "TIMESHEET-CREATED-4711"},
	}
	if _, err := tryFallbackTurnAfterTools(l, fb, lwTurn{sender: "lineworks:U1"}, midTurn, 1); err == nil {
		t.Fatal("expected the mid-turn budget stop")
	}

	next := append(append([]providers.Message{}, midTurn...),
		providers.Message{Role: "assistant", Content: "[Interrupted] This turn was cut off because the monthly usage quota ran out."},
		providers.Message{Role: "user", Content: "did that get booked?"})
	runFallbackTurn(t, l, fb, lwTurn{sender: "lineworks:U1"}, next)
	argv := cli.argv(t, 1)
	if slices.Contains(argv, "--resume") {
		t.Fatalf("the capfb session was still warm after the interrupted turn: %v", argv)
	}
	prompt := argv[len(argv)-1]
	for _, want := range []string{"mcp_odoo_create_timesheet", "TIMESHEET-CREATED-4711", "[Interrupted]"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt lacks %q; tail: %q", want, prompt[max(0, len(prompt)-250):])
		}
	}
	if strings.Contains(prompt, "S3CR3T-ARG") {
		t.Fatal("tool call arguments must not be replayed into the prompt")
	}
}
