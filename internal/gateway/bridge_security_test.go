package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// Spec: gateway-bridge-security (design D5 / D6). These tests drive the REAL
// bridgeContextMiddleware; the last group also drives the real bridge handler
// behind it and reads the actual tools/list answer.

const secGatewayToken = "test-gateway-token"

type bridgeReq struct {
	agentID, userID, channel, chatID, peerKind, workspace, tenantID string
	localKey, sessionKey, channelType, senderID                     string
	delegationID, delegationInputs                                  string
}

func (b bridgeReq) fields() providers.BridgeSigFields {
	return providers.BridgeSigFields{
		AgentID: b.agentID, UserID: b.userID, Channel: b.channel, ChatID: b.chatID,
		PeerKind: b.peerKind, Workspace: b.workspace, TenantID: b.tenantID,
		LocalKey: b.localKey, SessionKey: b.sessionKey,
		ChannelType: b.channelType, SenderID: b.senderID,
		DelegationID: b.delegationID, DelegationInputs: b.delegationInputs,
	}
}

func (b bridgeReq) request(sig string, body io.Reader) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/mcp/bridge", body)
	set := func(k, v string) {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	set("X-Agent-ID", b.agentID)
	set("X-User-ID", b.userID)
	set("X-Channel", b.channel)
	set("X-Chat-ID", b.chatID)
	set("X-Peer-Kind", b.peerKind)
	set("X-Workspace", b.workspace)
	set("X-Tenant-ID", b.tenantID)
	set("X-Local-Key", b.localKey)
	set("X-Session-Key", b.sessionKey)
	set("X-Channel-Type", b.channelType)
	set("X-Sender-ID", b.senderID)
	set("X-Delegation-ID", b.delegationID)
	set("X-Delegation-Inputs", b.delegationInputs)
	set("X-Bridge-Sig", sig)
	return req
}

// legacyL1Sig is the pre-upgrade format covering localKey|sessionKey|channelType|senderID.
func (b bridgeReq) legacyL1Sig() string {
	return providers.SignBridgeContext(secGatewayToken, b.agentID, b.userID, b.channel, b.chatID,
		b.peerKind, b.workspace, b.tenantID, b.localKey, b.sessionKey, b.channelType, b.senderID)
}

// legacyNoTenantSig is the pre-tenant format: the tenant header is NOT covered.
func (b bridgeReq) legacyNoTenantSig() string {
	return providers.SignBridgeContext(secGatewayToken, b.agentID, b.userID, b.channel, b.chatID,
		b.peerKind, b.workspace, "")
}

type seenCtx struct {
	called   bool
	sender   string
	chanType string
	tenant   uuid.UUID
	userID   string
	delegID  string
}

func runMiddleware(t *testing.T, b bridgeReq, sig string) (int, seenCtx) {
	t.Helper()
	var seen seenCtx
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen.called = true
		seen.sender = store.SenderIDFromContext(r.Context())
		seen.chanType = tools.ToolChannelTypeFromCtx(r.Context())
		seen.tenant = store.TenantIDFromContext(r.Context())
		seen.userID = store.UserIDFromContext(r.Context())
		seen.delegID = tools.DelegationIDFromCtx(r.Context())
	})
	mw := bridgeContextMiddleware(secGatewayToken, &stubAgentKeyStore{ag: &store.AgentData{AgentKey: "a"}}, next)
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, b.request(sig, nil))
	return rec.Code, seen
}

func lineworksReq() bridgeReq {
	return bridgeReq{
		agentID: uuid.NewString(), userID: "group-1", channel: "lineworks", chatID: "g1",
		peerKind: "group", workspace: "/ws", tenantID: uuid.NewString(),
		localKey: "lk", sessionKey: "sk", channelType: "lineworks", senderID: "lineworks:alice",
	}
}

// Normal CLI tool call in a LINE WORKS conversation: new signature accepted,
// sender, channel type and tenant verified.
func TestBridgeSecurity_NewSignature_VerifiesSenderAndTenant(t *testing.T) {
	b := lineworksReq()
	code, seen := runMiddleware(t, b, providers.SignBridgeFields(secGatewayToken, b.fields()))
	if code != http.StatusOK || !seen.called {
		t.Fatalf("status=%d called=%v", code, seen.called)
	}
	if seen.sender != b.senderID || seen.chanType != b.channelType {
		t.Fatalf("verified sender/channelType not injected: sender=%q channelType=%q", seen.sender, seen.chanType)
	}
	if seen.tenant.String() != b.tenantID {
		t.Fatalf("verified tenant not injected: %v", seen.tenant)
	}
}

// Old-format signature plus an injected sender header: accepted, sender unverified.
func TestBridgeSecurity_OldSignature_SenderHeaderIgnored(t *testing.T) {
	b := lineworksReq()
	code, seen := runMiddleware(t, b, b.legacyL1Sig())
	if code != http.StatusOK || !seen.called {
		t.Fatalf("an in-flight old-format session must still be accepted: status=%d", code)
	}
	if seen.sender != "" || seen.chanType != "" {
		t.Fatalf("sender/channelType must not be trusted from an old tier: sender=%q channelType=%q", seen.sender, seen.chanType)
	}
}

// Old tier without tenant coverage: the tenant header must not select the tenant.
func TestBridgeSecurity_PreTenantSignature_TenantHeaderIgnored(t *testing.T) {
	b := lineworksReq()
	code, seen := runMiddleware(t, b, b.legacyNoTenantSig())
	if code != http.StatusOK {
		t.Fatalf("status=%d", code)
	}
	if seen.tenant != uuid.Nil {
		t.Fatalf("unverified tenant header selected tenant %v", seen.tenant)
	}
}

// A signature that covers delegation fields must not mark the sender verified.
func TestBridgeSecurity_DelegationSignature_NotASenderSignature(t *testing.T) {
	b := lineworksReq()
	b.delegationID, b.delegationInputs = "deleg-1", "/inputs"
	code, seen := runMiddleware(t, b, providers.SignBridgeFields(secGatewayToken, b.fields()))
	if code != http.StatusOK {
		t.Fatalf("status=%d", code)
	}
	if seen.sender != "" || seen.chanType != "" {
		t.Fatalf("a delegation request must not verify the sender: sender=%q channelType=%q", seen.sender, seen.chanType)
	}
	if seen.delegID != "deleg-1" {
		t.Fatalf("signed delegation context not injected, got %q", seen.delegID)
	}
}

// A sender signature (old format) with delegation headers is rejected with 403.
func TestBridgeSecurity_SenderSignature_WithDelegationHeaders_Forbidden(t *testing.T) {
	b := lineworksReq()
	sig := b.legacyL1Sig() // computed WITHOUT delegation fields
	b.delegationID, b.delegationInputs = "deleg-1", "/inputs"
	code, seen := runMiddleware(t, b, sig)
	if code != http.StatusForbidden || seen.called {
		t.Fatalf("status=%d called=%v, want 403", code, seen.called)
	}
}

// Only one of the two delegation headers: 403 with the explicit reason (not the
// generic bad-signature answer), regardless of signature.
func TestBridgeSecurity_IncompleteDelegation_Forbidden(t *testing.T) {
	for _, tc := range []struct{ name, id, inputs string }{
		{"id only", "deleg-1", ""},
		{"inputs only", "", "/inputs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := lineworksReq()
			b.delegationID, b.delegationInputs = tc.id, tc.inputs
			var called bool
			mw := bridgeContextMiddleware(secGatewayToken, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, b.request(providers.SignBridgeFields(secGatewayToken, b.fields()), nil))
			if rec.Code != http.StatusForbidden || called {
				t.Fatalf("status=%d called=%v, want 403", rec.Code, called)
			}
			if !strings.Contains(rec.Body.String(), "incomplete delegation") {
				t.Fatalf("403 body = %q, want the explicit incomplete-delegation reason", rec.Body.String())
			}
		})
	}
}

// Forged sender header under a valid new-format signature: rejected.
func TestBridgeSecurity_ForgedSenderUnderNewSignature_Forbidden(t *testing.T) {
	b := lineworksReq()
	sig := providers.SignBridgeFields(secGatewayToken, b.fields())
	b.senderID = "lineworks:mallory"
	code, seen := runMiddleware(t, b, sig)
	if code != http.StatusForbidden || seen.called {
		t.Fatalf("status=%d called=%v, want 403", code, seen.called)
	}
}

// ---- full path: real middleware -> real bridge -> actual tools/list ----

// credStore serves one per-user-credential server, with credentials ONLY for
// the claimed sender's personal identity; it records every actor it is asked about.
type credStore struct {
	store.MCPServerStore
	server    store.MCPAccessInfo
	credOwner string
	mu        sync.Mutex
	asked     []string // ListAccessible callers
	credAsked []string // GetUserCredentials callers
}

// credAskedFor reports whether personal credentials were looked up for user.
// (ListAccessible(claimed) is allowed for unverified senders: it only subtracts.)
func (c *credStore) credAskedFor(user string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range c.credAsked {
		if a == user {
			return true
		}
	}
	return false
}

func (c *credStore) ListAccessible(_ context.Context, _ uuid.UUID, userID string) ([]store.MCPAccessInfo, error) {
	c.mu.Lock()
	c.asked = append(c.asked, userID)
	c.mu.Unlock()
	if userID != c.credOwner {
		return nil, nil
	}
	return []store.MCPAccessInfo{c.server}, nil
}

func (c *credStore) GetUserCredentials(_ context.Context, _ uuid.UUID, userID string) (*store.MCPUserCredentials, error) {
	c.mu.Lock()
	c.credAsked = append(c.credAsked, userID)
	c.mu.Unlock()
	if userID != c.credOwner {
		return nil, nil
	}
	return &store.MCPUserCredentials{APIKey: "alice-personal-key"}, nil
}

func (c *credStore) DeleteUserCredentials(context.Context, uuid.UUID, string) error { return nil }

func (c *credStore) askedFor(user string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range c.asked {
		if a == user {
			return true
		}
	}
	return false
}

func startPersonalMCPServer(t *testing.T) string {
	t.Helper()
	srv := mcpserver.NewMCPServer("personal", "1.0")
	srv.AddTool(mcpgo.NewTool("ping"), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText("pong"), nil
	})
	ts := httptest.NewServer(mcpserver.NewStreamableHTTPServer(srv))
	t.Cleanup(ts.Close)
	return ts.URL
}

func listBridgeTools(t *testing.T, b bridgeReq, sig string, cs *credStore) []string {
	t.Helper()
	return listBridgeToolsWith(t, b, sig, cs)
}

func listBridgeToolsWith(t *testing.T, b bridgeReq, sig string, cs store.MCPServerStore) []string {
	t.Helper()
	reg := tools.NewRegistry()
	pe := tools.NewPolicyEngine(&config.ToolsConfig{})
	bridge := mcpbridge.NewBridgeServer(reg, "test", nil, pe, cs, mcpbridge.NewPool(mcpbridge.PoolConfig{}), nil)
	mw := bridgeContextMiddleware(secGatewayToken, &stubAgentKeyStore{ag: &store.AgentData{AgentKey: "a"}}, bridge)

	post := func(method string, params any, sid string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := b.request(sig, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		return rec
	}
	// The force-route bridge hands out a fresh session id on initialize; the
	// CLI then lists tools on that session.
	initRec := post("initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "1"},
	}, "")
	if initRec.Code != http.StatusOK {
		t.Fatalf("initialize answered %d: %s", initRec.Code, initRec.Body.String())
	}
	rec := post("tools/list", map[string]any{}, initRec.Header().Get("Mcp-Session-Id"))
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list answered %d: %s", rec.Code, rec.Body.String())
	}
	text := rec.Body.String()
	if i := strings.Index(text, "data:"); i >= 0 {
		text = strings.TrimSpace(strings.SplitN(text[i+len("data:"):], "\n", 2)[0])
	}
	var out struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("tools/list answer is not JSON: %q", rec.Body.String())
	}
	var names []string
	for _, tl := range out.Result.Tools {
		names = append(names, tl.Name)
	}
	return names
}

func newCredStore(t *testing.T, owner string) *credStore {
	return &credStore{
		credOwner: owner,
		server: store.MCPAccessInfo{Server: store.MCPServerData{
			BaseModel: store.BaseModel{ID: uuid.New()},
			Name:      "personal-srv",
			Enabled:   true,
			Transport: "streamable-http",
			URL:       startPersonalMCPServer(t),
			Settings:  json.RawMessage(`{"require_user_credentials":true}`),
		}},
	}
}

func hasToolSuffix(names []string, suffix string) bool {
	for _, n := range names {
		if strings.HasSuffix(n, suffix) {
			return true
		}
	}
	return false
}

// Control: with the sender VERIFIED, the sender's own per-user tool is offered
// (proves the harness reaches the real MCP server, so the negatives below are not vacuous).
func TestBridgeSecurity_VerifiedSender_GetsOwnPersonalTool(t *testing.T) {
	b := lineworksReq()
	cs := newCredStore(t, b.senderID)
	names := listBridgeTools(t, b, providers.SignBridgeFields(secGatewayToken, b.fields()), cs)
	if !hasToolSuffix(names, "ping") {
		t.Fatalf("verified sender should receive its personal tool; listed=%v asked=%v", names, cs.asked)
	}
}

// Old-format signature + injected sender header: no personal tool, and the
// gateway must not even look up the claimed sender's credentials.
func TestBridgeSecurity_UnverifiedSender_NoPersonalTools(t *testing.T) {
	b := lineworksReq()
	cs := newCredStore(t, b.senderID)
	names := listBridgeTools(t, b, b.legacyL1Sig(), cs)
	if hasToolSuffix(names, "ping") {
		t.Fatalf("unverified sender received a per-user credential tool: %v", names)
	}
	if cs.credAskedFor(b.senderID) {
		t.Fatalf("gateway acted as the unverified claimed sender %q (asked %v)", b.senderID, cs.credAsked)
	}
}

// Unverified tenant: the tenant header must not select a tenant, so no
// per-user credential tool is offered even for a verified-looking identity.
func TestBridgeSecurity_UnverifiedTenant_NoPersonalTools(t *testing.T) {
	b := lineworksReq()
	cs := newCredStore(t, b.senderID)
	names := listBridgeTools(t, b, b.legacyNoTenantSig(), cs)
	if hasToolSuffix(names, "ping") {
		t.Fatalf("unverified tenant received a per-user credential tool: %v", names)
	}
	if len(cs.asked) != 0 {
		t.Fatalf("no store lookup may happen without a verified tenant, asked=%v", cs.asked)
	}
}

// ---- fix round item 4: unverified sender in a DIRECT chat ----

func dmReq() bridgeReq {
	return bridgeReq{
		agentID: uuid.NewString(), userID: "user-dm-1", channel: "telegram", chatID: "dm1",
		peerKind: "direct", workspace: "/ws", tenantID: uuid.NewString(),
		localKey: "lk", sessionKey: "sk", channelType: "telegram",
	}
}

// Control: a verified DM request gets the personal tool keyed by userID.
func TestBridgeSecurity_DirectChat_VerifiedSender_GetsPersonalTool(t *testing.T) {
	b := dmReq()
	cs := newCredStore(t, b.userID)
	names := listBridgeTools(t, b, providers.SignBridgeFields(secGatewayToken, b.fields()), cs)
	if !hasToolSuffix(names, "ping") {
		t.Fatalf("verified DM request should receive its personal tool; listed=%v asked=%v", names, cs.asked)
	}
}

// Spec "Unverified sender gets no personal tools" is not limited to groups: an
// old-format signature in a DM must not unlock the user's personal credentials.
func TestBridgeSecurity_DirectChat_UnverifiedSender_NoPersonalTools(t *testing.T) {
	b := dmReq()
	cs := newCredStore(t, b.userID)
	names := listBridgeTools(t, b, b.legacyL1Sig(), cs)
	if hasToolSuffix(names, "ping") {
		t.Fatalf("unverified DM sender received a per-user credential tool: %v", names)
	}
	if cs.credAskedFor(b.userID) {
		t.Fatalf("gateway looked up personal credentials for an unverified sender (asked %v)", cs.credAsked)
	}
}

// A delegation request never verifies the sender, DM or not.
func TestBridgeSecurity_DirectChat_DelegationRequest_NoPersonalTools(t *testing.T) {
	b := dmReq()
	b.delegationID, b.delegationInputs = "deleg-1", "/in"
	cs := newCredStore(t, b.userID)
	names := listBridgeTools(t, b, providers.SignBridgeFields(secGatewayToken, b.fields()), cs)
	if hasToolSuffix(names, "ping") {
		t.Fatalf("delegation request received a per-user credential tool: %v", names)
	}
}

// ---- review round M1: unverified sender still gets SHARED-credential servers ----

// mixedStore serves one shared-credential server and one per-user-credential
// server. Personal credentials exist only for credOwner; every credential lookup
// is recorded.
type mixedStore struct {
	store.MCPServerStore
	shared, personal store.MCPAccessInfo
	credOwner        string
	mu               sync.Mutex
	credLookups      []string
}

func (m *mixedStore) ListAccessible(context.Context, uuid.UUID, string) ([]store.MCPAccessInfo, error) {
	return []store.MCPAccessInfo{m.shared, m.personal}, nil
}

func (m *mixedStore) GetUserCredentials(_ context.Context, _ uuid.UUID, userID string) (*store.MCPUserCredentials, error) {
	m.mu.Lock()
	m.credLookups = append(m.credLookups, userID)
	m.mu.Unlock()
	if userID != m.credOwner {
		return nil, nil
	}
	return &store.MCPUserCredentials{APIKey: "alice-personal-key"}, nil
}

func (m *mixedStore) DeleteUserCredentials(context.Context, uuid.UUID, string) error { return nil }

func newMixedStore(t *testing.T, owner string) *mixedStore {
	url := startPersonalMCPServer(t)
	mk := func(name, settings string) store.MCPAccessInfo {
		return store.MCPAccessInfo{Server: store.MCPServerData{
			BaseModel: store.BaseModel{ID: uuid.New()},
			Name:      name, Enabled: true, Transport: "streamable-http", URL: url,
			Settings: json.RawMessage(settings),
		}}
	}
	return &mixedStore{
		credOwner: owner,
		shared:    mk("shared-srv", `{}`),
		personal:  mk("personal-srv", `{"require_user_credentials":true}`),
	}
}

func listBridgeToolsMixed(t *testing.T, b bridgeReq, sig string, ms *mixedStore) []string {
	t.Helper()
	// Reuse the harness: it only needs an MCPServerStore.
	return listBridgeToolsWith(t, b, sig, ms)
}

func TestBridgeSecurity_VerifiedSender_GetsSharedAndPersonalServers(t *testing.T) {
	b := lineworksReq()
	ms := newMixedStore(t, b.senderID)
	names := listBridgeToolsMixed(t, b, providers.SignBridgeFields(secGatewayToken, b.fields()), ms)
	if !hasToolSuffix(names, "mcp_shared_srv__ping") || !hasToolSuffix(names, "mcp_personal_srv__ping") {
		t.Fatalf("verified sender should get both servers: %v", names)
	}
}

func TestBridgeSecurity_UnverifiedSender_KeepsSharedDropsPersonal(t *testing.T) {
	b := lineworksReq()
	ms := newMixedStore(t, b.senderID)
	names := listBridgeToolsMixed(t, b, b.legacyL1Sig(), ms)
	if !hasToolSuffix(names, "mcp_shared_srv__ping") {
		t.Fatalf("unverified sender must still get the shared-credential server: %v", names)
	}
	if hasToolSuffix(names, "mcp_personal_srv__ping") {
		t.Fatalf("unverified sender received a per-user credential tool: %v", names)
	}
	if len(ms.credLookups) != 0 {
		t.Fatalf("no personal-credential lookup may happen for an unverified sender: %v", ms.credLookups)
	}
}

func TestBridgeSecurity_DelegationRequest_KeepsSharedDropsPersonal(t *testing.T) {
	b := dmReq()
	b.delegationID, b.delegationInputs = "deleg-1", "/in"
	ms := newMixedStore(t, b.userID)
	names := listBridgeToolsMixed(t, b, providers.SignBridgeFields(secGatewayToken, b.fields()), ms)
	if !hasToolSuffix(names, "mcp_shared_srv__ping") {
		t.Fatalf("delegation request must still get the shared-credential server: %v", names)
	}
	if hasToolSuffix(names, "mcp_personal_srv__ping") || len(ms.credLookups) != 0 {
		t.Fatalf("delegation request got personal tools or looked up credentials: %v lookups=%v", names, ms.credLookups)
	}
}

// ---- review round M1 follow-up: the claimed user can only SUBTRACT ----

// perUserStore models mcp_user_grants: a server disabled for a user disappears
// from ListAccessible(thatUser); extra (hypothetical) additive per-user grants
// would appear only for that user. ListAccessible("") is the agent-level set.
type perUserStore struct {
	store.MCPServerStore
	shared   store.MCPAccessInfo
	disabled map[string]bool // user -> shared server disabled for that user
	extraFor map[string]store.MCPAccessInfo
	mu       sync.Mutex
	credAsk  []string
}

func (p *perUserStore) ListAccessible(_ context.Context, _ uuid.UUID, userID string) ([]store.MCPAccessInfo, error) {
	var out []store.MCPAccessInfo
	if userID == "" || !p.disabled[userID] {
		out = append(out, p.shared)
	}
	if extra, ok := p.extraFor[userID]; ok {
		out = append(out, extra)
	}
	return out, nil
}

func (p *perUserStore) GetUserCredentials(_ context.Context, _ uuid.UUID, userID string) (*store.MCPUserCredentials, error) {
	p.mu.Lock()
	p.credAsk = append(p.credAsk, userID)
	p.mu.Unlock()
	return nil, nil
}

func (p *perUserStore) DeleteUserCredentials(context.Context, uuid.UUID, string) error { return nil }

func newPerUserStore(t *testing.T) *perUserStore {
	url := startPersonalMCPServer(t)
	mk := func(name string) store.MCPAccessInfo {
		return store.MCPAccessInfo{Server: store.MCPServerData{
			BaseModel: store.BaseModel{ID: uuid.New()},
			Name:      name, Enabled: true, Transport: "streamable-http", URL: url,
			Settings: json.RawMessage(`{}`),
		}}
	}
	return &perUserStore{
		shared:   mk("shared-srv"),
		disabled: map[string]bool{},
		extraFor: map[string]store.MCPAccessInfo{"group-1": mk("extra-srv")},
	}
}

func TestBridgeSecurity_Unverified_ClaimedUserDisabledSharedServer_Hidden(t *testing.T) {
	b := lineworksReq()
	ps := newPerUserStore(t)
	ps.disabled[b.userID] = true
	names := listBridgeToolsWith(t, b, b.legacyL1Sig(), ps)
	if hasToolSuffix(names, "mcp_shared_srv__ping") {
		t.Fatalf("a server disabled for the claimed user must stay hidden from an unverified request: %v", names)
	}
}

func TestBridgeSecurity_Unverified_OtherUserDisabledSharedServer_Visible(t *testing.T) {
	b := lineworksReq()
	ps := newPerUserStore(t)
	ps.disabled["someone-else"] = true
	names := listBridgeToolsWith(t, b, b.legacyL1Sig(), ps)
	if !hasToolSuffix(names, "mcp_shared_srv__ping") {
		t.Fatalf("a server disabled only for another user must stay visible: %v", names)
	}
}

func TestBridgeSecurity_Unverified_ClaimedUserExtraGrantNotAdded(t *testing.T) {
	b := lineworksReq()
	ps := newPerUserStore(t)
	names := listBridgeToolsWith(t, b, b.legacyL1Sig(), ps)
	if hasToolSuffix(names, "mcp_extra_srv__ping") {
		t.Fatalf("a server only the claimed user would be granted must not be offered to an unverified request: %v", names)
	}
	if !hasToolSuffix(names, "mcp_shared_srv__ping") {
		t.Fatalf("control: the agent-level shared server must be offered: %v", names)
	}
	if len(ps.credAsk) != 0 {
		t.Fatalf("no personal-credential lookup for an unverified sender: %v", ps.credAsk)
	}
}

// Control: a verified sender is unaffected (still keyed by its own identity).
func TestBridgeSecurity_Verified_ClaimedUserExtraGrantStillOffered(t *testing.T) {
	b := lineworksReq()
	b.senderID, b.userID = "group-1", "group-1"
	ps := newPerUserStore(t)
	names := listBridgeToolsWith(t, b, providers.SignBridgeFields(secGatewayToken, b.fields()), ps)
	if !hasToolSuffix(names, "mcp_extra_srv__ping") {
		t.Fatalf("verified sender keeps its per-user view: %v", names)
	}
}
