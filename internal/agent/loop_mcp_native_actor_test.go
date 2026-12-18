package agent

import (
	"bytes"
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/pipeline"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// Native-loop per-user MCP credential lookup for LINE WORKS / LINE.
// Spec: gateway-native-mcp-credentials (change gateway-native-api-agents).
//
// The credential owner key on the native loop MUST equal the bridge path's
// actor identity (mcpbridge.ResolveActorUserID): the sender's channel identity,
// never the group composite and never the merged tenant-user UUID.

// lookupRecorder is an MCPServerStore that records every user id the loop
// uses to look up per-user credentials. It never returns credentials, so the
// per-user tool build stops right after the lookup.
type lookupRecorder struct {
	trackingMCPServerStore
	mu   sync.Mutex
	keys []string
}

func newLookupRecorder() *lookupRecorder {
	r := &lookupRecorder{}
	r.trackingMCPServerStore.onGetUserCredentials = func(_ context.Context, _ uuid.UUID, userID string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.keys = append(r.keys, userID)
	}
	return r
}

func (r *lookupRecorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]string(nil), r.keys...)
	sort.Strings(out)
	return out
}

func newCredLoop(t *testing.T, st store.MCPServerStore) *Loop {
	t.Helper()
	return &Loop{
		id:       "agent-under-test",
		tenantID: uuid.New(),
		tools:    tools.NewRegistry(),
		mcpPool:  newTestPool(t),
		mcpStore: st,
		mcpUserCredSrvs: []store.MCPAccessInfo{{Server: store.MCPServerData{
			BaseModel: store.BaseModel{ID: uuid.New()},
			Name:      "odoo-prod",
			Transport: "http",
			URL:       "http://127.0.0.1:1",
		}}},
	}
}

// nativeCtx builds the context the way loop_context.go does for a run:
// UserID is the (possibly rewritten) routing id, SenderID the raw sender, and
// credUserID (when non-empty) the merged tenant-user identity resolved by
// resolveCredentialUserID.
func nativeCtx(userID, senderID, credUserID string) context.Context {
	ctx := store.WithUserID(context.Background(), userID)
	if senderID != "" {
		ctx = store.WithSenderID(ctx, senderID)
	}
	if credUserID != "" && credUserID != userID {
		ctx = store.WithCredentialUserID(ctx, credUserID)
	}
	return ctx
}

type actorCase struct {
	name        string
	channelType string
	peerKind    string
	userID      string // routing id after gateway rewrites
	senderID    string
	credUserID  string // merged tenant-user UUID (resolveCredentialUserID output), "" = none
	want        string // the one key the lookup must use
}

var actorCases = []actorCase{
	{"lineworks_dm", "lineworks", "direct", "lineworks:U1", "lineworks:U1", "", "lineworks:U1"},
	{"lineworks_group", "lineworks", "group", "group:lineworks-hub:C1", "lineworks:U1", "", "lineworks:U1"},
	{"lineworks_dm_merged_contact", "lineworks", "direct", "11111111-2222-3333-4444-555555555555", "lineworks:U1",
		"11111111-2222-3333-4444-555555555555", "lineworks:U1"},
	{"lineworks_group_sender_merged", "lineworks", "group", "group:lineworks-hub:C1", "lineworks:U1",
		"11111111-2222-3333-4444-555555555555", "lineworks:U1"},
	{"lineworks_group_second_member", "lineworks", "group", "group:lineworks-hub:C1", "lineworks:U2", "", "lineworks:U2"},
	{"line_official_group_unbound", "line", "group", "group:line-example:C9", "Uline-public-1", "", "Uline-public-1"},
	{"line_official_dm_unbound", "line", "direct", "Uline-public-1", "Uline-public-1", "", "Uline-public-1"},
	// System identities (curation / cron): no sender, never a per-user key.
	{"system_curation", "lineworks", "group", "system:curation", "", "", "system:curation"},
	// Other channels keep the existing lookup (group-owned credentials).
	{"telegram_group_keeps_group_credential", "telegram", "group", "group:telegram:-100456", "tg:42", "group:telegram:-100456", "group:telegram:-100456"},
}

// Tool listing (loop_pipeline_callbacks.go makeBuildFilteredTools).
func TestNativeLoopToolListCredentialKey(t *testing.T) {
	for _, tc := range actorCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newLookupRecorder()
			l := newCredLoop(t, rec)
			req := &RunRequest{UserID: tc.userID, SenderID: tc.senderID, PeerKind: tc.peerKind, ChannelType: tc.channelType}
			state := &pipeline.RunState{
				Ctx:      nativeCtx(tc.userID, tc.senderID, tc.credUserID),
				Messages: pipeline.NewMessageBuffer(providers.Message{Role: "system", Content: "sys"}),
				Input: &pipeline.RunInput{
					UserID: tc.userID, SenderID: tc.senderID, PeerKind: tc.peerKind, ChannelType: tc.channelType,
				},
			}
			if _, err := l.makeBuildFilteredTools(req)(state); err != nil {
				t.Fatalf("build tools: %v", err)
			}
			got := rec.seen()
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("credential lookup keys = %v, want exactly [%s]", got, tc.want)
			}
		})
	}
}

// fakeUserTool stands in for a per-user BridgeTool; it reports whose it is.
type fakeUserTool struct{ owner string }

func (f fakeUserTool) Name() string               { return "mcp_odoo_search" }
func (f fakeUserTool) Description() string        { return "owner " + f.owner }
func (f fakeUserTool) Parameters() map[string]any { return map[string]any{} }
func (f fakeUserTool) Execute(_ context.Context, _ map[string]any) *tools.Result {
	return &tools.Result{ForLLM: "ran-as:" + f.owner}
}

// Tool execution (loop_pipeline_tool_callbacks.go makeExecuteToolRaw): the
// per-user tool executed must be the one cached under the sender's identity.
func TestNativeLoopToolExecCredentialKey(t *testing.T) {
	for _, tc := range actorCases {
		if tc.name == "system_curation" || tc.name == "telegram_group_keeps_group_credential" {
			continue // no per-user tool cached for these; covered by the list test
		}
		t.Run(tc.name, func(t *testing.T) {
			l := newCredLoop(t, newLookupRecorder())
			// Per-user tools cached under the actor key (what getUserMCPTools stores).
			l.mcpUserTools.Store(tc.want, []tools.Tool{fakeUserTool{owner: tc.want}})
			// A different user's cache entry must never be reached.
			l.mcpUserTools.Store("lineworks:OTHER", []tools.Tool{fakeUserTool{owner: "lineworks:OTHER"}})

			req := &RunRequest{UserID: tc.userID, SenderID: tc.senderID, PeerKind: tc.peerKind, ChannelType: tc.channelType}
			msg, _, err := l.makeExecuteToolRaw(req)(nativeCtx(tc.userID, tc.senderID, tc.credUserID),
				providers.ToolCall{ID: "c1", Name: "mcp_odoo_search", Arguments: map[string]any{}})
			if err != nil {
				t.Fatalf("exec: %v", err)
			}
			if want := "ran-as:" + tc.want; !strings.Contains(msg.Content, want) {
				t.Fatalf("tool result = %q, want it to contain %q", msg.Content, want)
			}
		})
	}
}

// captureLogs swaps the default slog logger for one that writes text records
// at all levels into a buffer, restoring the previous default on cleanup.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func logLinesAtOrAbove(buf *bytes.Buffer, minLevel string) []string {
	order := map[string]int{"DEBUG": 0, "INFO": 1, "WARN": 2, "ERROR": 3}
	var out []string
	for _, line := range strings.Split(buf.String(), "\n") {
		for _, f := range strings.Fields(line) {
			if lv, ok := strings.CutPrefix(f, "level="); ok && order[lv] >= order[minLevel] {
				out = append(out, line)
			}
		}
	}
	return out
}

// Missing per-user credentials must be visible at Info for a bound sender,
// without credential values, and stay below Info for an unbound sender.
func TestNativeLoopMissingCredentialIsObservable(t *testing.T) {
	list := func(l *Loop, c actorCase) {
		req := &RunRequest{UserID: c.userID, SenderID: c.senderID, PeerKind: c.peerKind, ChannelType: c.channelType}
		state := &pipeline.RunState{
			Ctx:      nativeCtx(c.userID, c.senderID, c.credUserID),
			Messages: pipeline.NewMessageBuffer(providers.Message{Role: "system", Content: "sys"}),
			Input:    &pipeline.RunInput{UserID: c.userID, SenderID: c.senderID, PeerKind: c.peerKind, ChannelType: c.channelType},
		}
		if _, err := l.makeBuildFilteredTools(req)(state); err != nil {
			t.Fatalf("build tools: %v", err)
		}
	}

	t.Run("bound_group_sender_credential_deleted_logs_info", func(t *testing.T) {
		buf := captureLogs(t)
		list(newCredLoop(t, newLookupRecorder()), actorCases[1]) // lineworks_group, store has no creds
		lines := logLinesAtOrAbove(buf, "INFO")
		var hit string
		for _, ln := range lines {
			if strings.Contains(ln, "odoo-prod") && strings.Contains(ln, "agent-under-test") {
				hit = ln
			}
		}
		if hit == "" {
			t.Fatalf("no Info+ log naming agent and server for a bound sender's missing credential; Info+ lines: %q", lines)
		}
		if strings.Contains(hit, "lineworks:U1") {
			// actor kind is logged, not the raw identity value
			t.Fatalf("log line leaks actor identity value: %s", hit)
		}
	})

	t.Run("unbound_line_official_sender_stays_below_info", func(t *testing.T) {
		buf := captureLogs(t)
		list(newCredLoop(t, newLookupRecorder()), actorCases[5]) // line_official_group_unbound
		for _, ln := range logLinesAtOrAbove(buf, "INFO") {
			if strings.Contains(ln, "odoo-prod") {
				t.Fatalf("unbound sender's missing credential logged at Info+: %s", ln)
			}
		}
	})
}

// LOW-6: a LINE WORKS event without a user id yields senderID "lineworks:";
// that is not a bound identity (nothing after the prefix), so a missing
// credential stays below Info.
func TestCredentialActorEmptyLineWorksUIDIsNotBound(t *testing.T) {
	cases := map[string]bool{
		"lineworks:U1": true,
		"lineworks:":   false,
		"lineworks: ":  false,
		"":             false,
		"U1":           false,
	}
	for sender, wantBound := range cases {
		a := credentialActor(context.Background(), "group:lw:C1", sender, "group", "lineworks")
		if a.BoundSender != wantBound {
			t.Errorf("sender %q: BoundSender = %v, want %v", sender, a.BoundSender, wantBound)
		}
	}
}

// G7 (buildMessages call site): the per-user MCP tool descriptions put into the
// system prompt must come from the same actor key as the tool lookup, so a
// LINE WORKS group member sees their own tools, not none and not another's.
func TestMCPToolDescsUseCredentialActor(t *testing.T) {
	for _, tc := range actorCases {
		if tc.channelType != "lineworks" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			l := newCredLoop(t, newLookupRecorder())
			l.mcpUserTools.Store(tc.want, []tools.Tool{fakeUserTool{owner: tc.want}})
			l.mcpUserTools.Store("lineworks:OTHER", []tools.Tool{fakeUserTool{owner: "lineworks:OTHER"}})
			ctx := nativeCtx(tc.userID, tc.senderID, tc.credUserID)
			got := l.mcpToolDescsFor(ctx, []string{"mcp_odoo_search"}, tc.userID, tc.peerKind, tc.channelType)
			if got["mcp_odoo_search"] != "owner "+tc.want {
				t.Fatalf("descs = %v, want the description of %q's tool", got, tc.want)
			}
		})
	}
}
