package providers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nextlevelbuilder/goclaw/internal/config"
)

// bridgeHeaderEncPrefix marks a base64url-encoded bridge context header value.
//
// HTTP header field-values must be ISO-8859-1 (latin-1). The Node-based `claude`
// CLI's MCP HTTP client REJECTS non-latin-1 header bytes, so when a bridge
// context header carries non-ASCII content — e.g. `X-Channel`, `X-Session-Key`
// or `X-Workspace` derived from a CJK group name like "測試群組" — the CLI fails
// to connect to goclaw-bridge entirely (mcp_servers status "failed"), making
// ALL bridge tools (builtins AND force-routed external MCP tools) unavailable
// for that session. The old CRLF-only guard did not catch this.
//
// EncodeBridgeHeaderValue keeps pure printable-ASCII values verbatim (no
// behavior change, no HMAC impact) and base64url-encodes anything else behind
// this sentinel. DecodeBridgeHeaderValue (called by the gateway middleware)
// reverses it. The HMAC is always computed and verified over the RAW (decoded)
// value, so signing/verification is unaffected by transport encoding.
const bridgeHeaderEncPrefix = "=?b64?"

// EncodeBridgeHeaderValue returns an ASCII-safe transport encoding of a bridge
// context header value. See bridgeHeaderEncPrefix.
func EncodeBridgeHeaderValue(v string) string {
	if isPrintableASCII(v) {
		return v
	}
	return bridgeHeaderEncPrefix + base64.RawURLEncoding.EncodeToString([]byte(v))
}

// DecodeBridgeHeaderValue reverses EncodeBridgeHeaderValue. A value without the
// sentinel (legacy ASCII headers, or any non-encoded value) is returned as-is.
// A malformed encoded value is returned verbatim so HMAC verification then
// fail-closes rather than trusting a corrupted value.
func DecodeBridgeHeaderValue(v string) string {
	if !strings.HasPrefix(v, bridgeHeaderEncPrefix) {
		return v
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(v, bridgeHeaderEncPrefix))
	if err != nil {
		return v
	}
	return string(raw)
}

// HasControlChars reports whether a (decoded) bridge header value contains an
// ASCII control character (0x00-0x1F or 0x7F). Real context values never do, but
// DecodeBridgeHeaderValue can yield them from the base64 form, and the signed
// payload's version tag starts with NUL: the verifier must reject such values so
// a new-format payload cannot be re-split into a legacy-format one.
func HasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

// isPrintableASCII reports whether s contains only printable ASCII (0x20-0x7E),
// i.e. it is safe to emit verbatim as an HTTP header value.
func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

// MCPServerEntry represents a single MCP server config for CLI injection.
type MCPServerEntry struct {
	Name      string
	Transport string // "stdio", "sse", "streamable-http"
	Command   string
	Args      []string
	URL       string
	Headers   map[string]string
	Env       map[string]string
}

// MCPConfigData holds the base MCP server entries built at startup.
// Per-session configs are written via WriteMCPConfig with agent context injected.
//
// Per-agent DB-backed external MCP servers are NO LONGER injected here (docs/26
// §11 i-3b): they are force-routed through the goclaw-bridge so every external
// tool call traverses grant recheck + per-user credential resolution. Only
// static config-file servers (Servers) plus the goclaw-bridge entry are written.
type MCPConfigData struct {
	Servers      map[string]any // static config-file MCP server entries (stdio/sse/http)
	GatewayAddr  string
	GatewayToken string
}

// BuildCLIMCPConfigData builds the base MCP server map from config.
// Does NOT include the goclaw-bridge entry — that's added per-session
// with agent context headers in WriteMCPConfig.
func BuildCLIMCPConfigData(servers map[string]*config.MCPServerConfig, gatewayAddr string, gatewayToken ...string) *MCPConfigData {
	mcpServers := make(map[string]any, len(servers))

	for name, srv := range servers {
		if !srv.IsEnabled() {
			continue
		}
		entry := mcpServerEntryToConfig(MCPServerEntry{
			Name:      name,
			Transport: srv.Transport,
			Command:   srv.Command,
			Args:      srv.Args,
			URL:       srv.URL,
			Headers:   srv.Headers,
			Env:       srv.Env,
		})
		if len(entry) > 0 {
			mcpServers[name] = entry
		}
	}

	token := ""
	if len(gatewayToken) > 0 {
		token = gatewayToken[0]
	}

	return &MCPConfigData{
		Servers:      mcpServers,
		GatewayAddr:  gatewayAddr,
		GatewayToken: token,
	}
}

// mcpConfigBaseDir returns dataDir/mcp-configs, separate from workDir
// so agent cannot read tokens from the MCP config files.
func mcpConfigBaseDir() string {
	return filepath.Join(config.ResolvedDataDirFromEnv(), "mcp-configs")
}

// BridgeContext holds per-call context for MCP bridge headers.
type BridgeContext struct {
	AgentID   string
	UserID    string
	Channel   string
	ChatID    string
	PeerKind  string
	Workspace string
	TenantID  string
	LocalKey  string
	// SenderID is the individual sender (distinct from the group-scoped UserID).
	// Emitted as X-Sender-ID and covered by the bridge signature (see
	// SignBridgeFields) so it cannot be forged.
	SenderID string
	// ChannelType is the platform discriminator (e.g. "lineworks"), distinct
	// from Channel (the instance name). Emitted as X-Channel-Type and covered
	// by the bridge signature alongside SenderID.
	ChannelType string
	// DelegationID / DelegationInputs carry the delegation artifact context
	// (upstream). Emitted as X-Delegation-ID / X-Delegation-Inputs and covered
	// by the bridge signature; they must be set together.
	DelegationID     string
	DelegationInputs string
	// Subagent marks a subagent acting for the identity above. Used by the agy
	// bridge only, which keeps the tools denied to subagents from it.
	Subagent bool
	// Turn, set for a kept-alive process, says whom each turn acts for. Used by
	// the agy bridge only.
	Turn *BridgeTurn
	// UserTurn: the run answers a person's own message. False, the default,
	// means a system run (schedule, heartbeat, reminder, subagent). Carried to
	// the agy bridge's tools only; nothing is gated on it here.
	UserTurn bool
}

// WriteMCPConfig writes a per-session MCP config file with agent context headers.
// Files are stored at ~/.goclaw/mcp-configs/<safe-session-key>/mcp-config.json,
// outside the agent's workDir so tokens are not exposed.
// Skips write if content is unchanged. Returns the file path.
func (d *MCPConfigData) WriteMCPConfig(ctx context.Context, sessionKey string, bc BridgeContext) string {
	return d.writeMCPConfigInternal(ctx, sessionKey, sessionKey, bc)
}

func (d *MCPConfigData) writeMCPConfigInternal(ctx context.Context, sessionKey, dirKey string, bc BridgeContext) string {
	agentID, userID, channel, chatID := bc.AgentID, bc.UserID, bc.Channel, bc.ChatID
	peerKind, workspace, tenantID, localKey := bc.PeerKind, bc.Workspace, bc.TenantID, bc.LocalKey
	senderID, channelType := bc.SenderID, bc.ChannelType
	delegationID, delegationInputs := bc.DelegationID, bc.DelegationInputs
	// No AgentMCPLookup clause: per-agent DB external servers are NOT injected into
	// the CLI config (docs/26 §11 i-3b) — they reach the CLI only through the
	// goclaw-bridge entry, which enforces grant recheck + per-user credentials.
	if d == nil || (len(d.Servers) == 0 && d.GatewayAddr == "") {
		return ""
	}

	// Shallow-copy the outer map so we can add the bridge entry without mutating the shared base.
	// Inner server entries are not modified, so shallow copy is sufficient.
	// Per-agent DB external servers are intentionally NOT injected here (docs/26
	// §11 i-3b) — they reach the CLI ONLY via the goclaw-bridge entry below,
	// which enforces grant recheck + per-user creds. The only keys written are
	// the static config-file servers plus goclaw-bridge.
	servers := make(map[string]any, len(d.Servers)+1)
	maps.Copy(servers, d.Servers)

	// Build bridge entry with per-session agent context headers
	if d.GatewayAddr != "" {
		headers := make(map[string]string)
		if d.GatewayToken != "" {
			headers["Authorization"] = "Bearer " + d.GatewayToken
		}
		// Context header values are emitted via EncodeBridgeHeaderValue so that
		// non-ASCII content (e.g. a CJK group name in channel/workspace/session
		// key) is base64url-encoded and stays latin-1-safe — otherwise the
		// Node-based claude CLI rejects the header and the whole goclaw-bridge
		// connection fails. Pure-ASCII values pass through verbatim. The HMAC
		// below is computed over the RAW values, so signing is unaffected.
		if agentID != "" {
			headers["X-Agent-ID"] = EncodeBridgeHeaderValue(agentID)
		}
		if userID != "" {
			headers["X-User-ID"] = EncodeBridgeHeaderValue(userID)
		}
		if channel != "" {
			headers["X-Channel"] = EncodeBridgeHeaderValue(channel)
		}
		if chatID != "" {
			headers["X-Chat-ID"] = EncodeBridgeHeaderValue(chatID)
		}
		if peerKind != "" {
			headers["X-Peer-Kind"] = EncodeBridgeHeaderValue(peerKind)
		}
		if workspace != "" {
			headers["X-Workspace"] = EncodeBridgeHeaderValue(workspace)
		}
		if tenantID != "" {
			headers["X-Tenant-ID"] = EncodeBridgeHeaderValue(tenantID)
		}
		if localKey != "" {
			headers["X-Local-Key"] = EncodeBridgeHeaderValue(localKey)
		}
		if senderID != "" {
			headers["X-Sender-ID"] = EncodeBridgeHeaderValue(senderID)
		}
		if channelType != "" {
			headers["X-Channel-Type"] = EncodeBridgeHeaderValue(channelType)
		}
		if sessionKey != "" {
			headers["X-Session-Key"] = EncodeBridgeHeaderValue(sessionKey)
		}
		// Delegation values are encoded like every other context header (a path may
		// contain non-ASCII); the signature below covers the RAW values. A value
		// with CR/LF/NUL is not emitted but is still signed, so the bridge rejects
		// the request (fail closed) instead of running without the context.
		if delegationID != "" && !strings.ContainsAny(delegationID, "\r\n\x00") {
			headers["X-Delegation-ID"] = EncodeBridgeHeaderValue(delegationID)
		}
		if delegationInputs != "" && !strings.ContainsAny(delegationInputs, "\r\n\x00") {
			headers["X-Delegation-Inputs"] = EncodeBridgeHeaderValue(delegationInputs)
		}
		// HMAC signature over ALL context fields in ONE fixed order (see
		// SignBridgeFields) to prevent header forgery.
		if d.GatewayToken != "" && (agentID != "" || userID != "") {
			headers["X-Bridge-Sig"] = SignBridgeFields(d.GatewayToken, BridgeSigFields{
				AgentID:          agentID,
				UserID:           userID,
				Channel:          channel,
				ChatID:           chatID,
				PeerKind:         peerKind,
				Workspace:        workspace,
				TenantID:         tenantID,
				LocalKey:         localKey,
				SessionKey:       sessionKey,
				ChannelType:      channelType,
				SenderID:         senderID,
				DelegationID:     delegationID,
				DelegationInputs: delegationInputs,
			})
		}

		bridgeEntry := map[string]any{
			"url":  fmt.Sprintf("http://%s/mcp/bridge", d.GatewayAddr),
			"type": "http",
		}
		if len(headers) > 0 {
			bridgeEntry["headers"] = headers
		}
		servers["goclaw-bridge"] = bridgeEntry
	}

	if len(servers) == 0 {
		return ""
	}

	data, err := json.MarshalIndent(map[string]any{"mcpServers": servers}, "", "  ")
	if err != nil {
		slog.Warn("claude-cli: failed to marshal mcp config", "error", err)
		return ""
	}

	// Write to per-session dir outside workDir
	safe := sanitizePathSegment(dirKey)
	dir := filepath.Join(mcpConfigBaseDir(), safe)
	if err := os.MkdirAll(dir, 0700); err != nil {
		slog.Warn("claude-cli: failed to create mcp config dir", "error", err)
		return ""
	}

	path := filepath.Join(dir, "mcp-config.json")

	// Skip write if unchanged
	if existing, err := os.ReadFile(path); err == nil && string(existing) == string(data) {
		return path
	}
	// Atomic write: temp file + rename to prevent partial reads
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		slog.Warn("claude-cli: failed to write mcp config tmp", "error", err)
		return ""
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		slog.Warn("claude-cli: failed to rename mcp config", "error", err)
		return ""
	}

	return path
}

// mcpServerEntryToConfig converts an MCPServerEntry to the CLI MCP config format.
func mcpServerEntryToConfig(srv MCPServerEntry) map[string]any {
	entry := make(map[string]any)
	switch srv.Transport {
	case "stdio":
		if srv.Command != "" {
			entry["command"] = srv.Command
		}
		if len(srv.Args) > 0 {
			entry["args"] = srv.Args
		}
		if len(srv.Env) > 0 {
			entry["env"] = srv.Env
		}
	case "sse":
		if srv.URL != "" {
			entry["url"] = srv.URL
			entry["type"] = "sse"
		}
		if len(srv.Headers) > 0 {
			entry["headers"] = srv.Headers
		}
	case "streamable-http":
		if srv.URL != "" {
			entry["url"] = srv.URL
			entry["type"] = "http"
		}
		if len(srv.Headers) > 0 {
			entry["headers"] = srv.Headers
		}
	}
	return entry
}

// sanitizePathSegment makes a string safe for use as a single filesystem directory name.
// Replaces path separators and special chars, strips null bytes, handles ".." traversal,
// and truncates to 255 chars.
func sanitizePathSegment(s string) string {
	safe := strings.NewReplacer(":", "-", "/", "-", "\\", "-", "\x00", "").Replace(s)
	// Collapse any ".." sequences to prevent traversal
	safe = strings.ReplaceAll(safe, "..", "_")
	if len(safe) > 255 {
		safe = safe[:255]
	}
	if safe == "" || safe == "." {
		safe = "default"
	}
	return safe
}

// SignBridgeContext computes HMAC-SHA256 over all bridge context fields to prevent forgery.
// Payload: agentID|userID|channel|chatID|peerKind|workspace|tenantID
func SignBridgeContext(key, agentID, userID, channel, chatID, peerKind, workspace, tenantID string, extra ...string) string {
	mac := hmac.New(sha256.New, []byte(key))
	var payload strings.Builder
	payload.WriteString(agentID + "|" + userID + "|" + channel + "|" + chatID + "|" + peerKind + "|" + workspace + "|" + tenantID)
	for _, e := range extra {
		payload.WriteString("|" + e)
	}
	mac.Write([]byte(payload.String()))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyBridgeContext checks the HMAC signature against the PRE-UPGRADE (legacy)
// bridge signature formats. New code uses VerifyBridgeFields, which tries the
// new single-order format first and falls back to this function.
// Returns (ok, tenantVerified, senderVerified):
//   - ok: the signature matches some (possibly backward-compat) tier.
//   - tenantVerified: the tenantID field was HMAC-covered (false on pre-tenantID tiers).
//   - senderVerified: ALWAYS false. The legacy 4-extras tier has the same shape as
//     the old upstream delegation signature, so it cannot unambiguously cover
//     channelType/senderID; callers must NOT trust X-Channel-Type / X-Sender-ID
//     from a legacy tier.
//
// Falls back to older formats for sessions whose MCP config predates a field.
func VerifyBridgeContext(key, agentID, userID, channel, chatID, peerKind, workspace, tenantID, sig string, extra ...string) (bool, bool, bool) {
	// L1 — full extras (localKey|sessionKey|channelType|senderID). Accepted for
	// in-flight sessions, but the sender is NOT verified: this shape is
	// indistinguishable from the old upstream delegation signature
	// (localKey|sessionKey|delegationID|delegationInputs).
	expected := SignBridgeContext(key, agentID, userID, channel, chatID, peerKind, workspace, tenantID, extra...)
	if hmac.Equal([]byte(expected), []byte(sig)) {
		return true, true, false
	}
	// L2 — localKey+sessionKey only (config predates channelType/senderID, or the
	// J-rollout transition window). tenantID still covered; sender extras are not.
	if len(extra) >= 2 {
		base := SignBridgeContext(key, agentID, userID, channel, chatID, peerKind, workspace, tenantID, extra[:2]...)
		if hmac.Equal([]byte(base), []byte(sig)) {
			return true, true, false
		}
	}
	// L3 — without extra fields (pre-localKey sessions).
	noExtra := SignBridgeContext(key, agentID, userID, channel, chatID, peerKind, workspace, tenantID)
	if hmac.Equal([]byte(noExtra), []byte(sig)) {
		return true, true, false
	}
	// L4 — without tenantID (pre-tenantID sessions).
	noTenant := SignBridgeContext(key, agentID, userID, channel, chatID, peerKind, workspace, "")
	if hmac.Equal([]byte(noTenant), []byte(sig)) {
		return true, false, false
	}
	// L5 — without workspace or tenantID (oldest sessions).
	old := SignBridgeContext(key, agentID, userID, channel, chatID, peerKind, "", "")
	if hmac.Equal([]byte(old), []byte(sig)) {
		return true, false, false
	}
	return false, false, false
}

// BridgeSigFields is every field the bridge signature covers.
type BridgeSigFields struct {
	AgentID, UserID, Channel, ChatID, PeerKind, Workspace, TenantID string
	LocalKey, SessionKey                                            string
	ChannelType, SenderID                                           string
	DelegationID, DelegationInputs                                  string
}

// BridgeVerdict is the outcome of VerifyBridgeFields.
type BridgeVerdict struct {
	OK             bool
	TenantVerified bool
	SenderVerified bool
}

// bridgeSigV2Tag is the format/version marker prefixed to the signed payload
// (domain separation): a new-format payload can never equal an old-format one.
// It starts with a NUL byte, which cannot occur in an HTTP header value, so no
// old-format payload (which starts with the agent-id header) can begin with it.
const bridgeSigV2Tag = "\x00goclaw-bridge-sig-v2"

// SignBridgeFields signs ALL bridge context fields in ONE fixed order
// (design D5): base 7 fields (agent, user, channel, chat, peerKind, workspace,
// tenant) → localKey, sessionKey → channelType, senderID → delegationID,
// delegationInputs. Missing values are empty placeholders, so every position is
// always present. Each field is length-prefixed, so a "|" inside a value cannot
// shift a boundary into a neighbouring field.
func SignBridgeFields(key string, f BridgeSigFields) string {
	mac := hmac.New(sha256.New, []byte(key))
	var payload strings.Builder
	payload.WriteString(bridgeSigV2Tag)
	for _, v := range []string{
		f.AgentID, f.UserID, f.Channel, f.ChatID, f.PeerKind, f.Workspace, f.TenantID,
		f.LocalKey, f.SessionKey,
		f.ChannelType, f.SenderID,
		f.DelegationID, f.DelegationInputs,
	} {
		payload.WriteString("|" + strconv.Itoa(len(v)) + ":" + v)
	}
	mac.Write([]byte(payload.String()))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyBridgeFields verifies a bridge signature against the request's fields.
//
//   - Delegation headers present (either one): both are required, and ONLY the
//     new format is accepted — no fallback tier. Sender/channelType are NOT marked
//     verified on a delegation request (fail closed; delegation calls run
//     artifact tools, not per-user credential tools).
//   - No delegation: the new format verifies everything (tenant + sender).
//     Otherwise the pre-upgrade formats are accepted as before (older sessions
//     whose MCP config predates this format) but the sender is NEVER verified:
//     an old-format signature does not unambiguously cover channelType/senderID
//     (an old upstream delegation signature has the same shape as the old sender
//     signature), so X-Channel-Type / X-Sender-ID must not be trusted.
func VerifyBridgeFields(key string, f BridgeSigFields, sig string) BridgeVerdict {
	hasDelegationID, hasDelegationInputs := f.DelegationID != "", f.DelegationInputs != ""
	if hasDelegationID != hasDelegationInputs {
		return BridgeVerdict{}
	}
	if hmac.Equal([]byte(SignBridgeFields(key, f)), []byte(sig)) {
		return BridgeVerdict{OK: true, TenantVerified: true, SenderVerified: !hasDelegationID}
	}
	if hasDelegationID {
		return BridgeVerdict{}
	}
	ok, tenantVerified, _ := VerifyBridgeContext(key, f.AgentID, f.UserID, f.Channel, f.ChatID, f.PeerKind, f.Workspace, f.TenantID, sig, f.LocalKey, f.SessionKey, f.ChannelType, f.SenderID)
	return BridgeVerdict{OK: ok, TenantVerified: tenantVerified}
}
