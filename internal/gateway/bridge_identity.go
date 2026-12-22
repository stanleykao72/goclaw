package gateway

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// ResolvedIdentity is the identity-source-agnostic set of fields that the MCP
// bridge injects into the request context. Both the claude path (headers +
// HMAC, via bridgeContextMiddleware) and the agy path (per-session loopback
// port, via BridgeSessionListeners) build one of these and call
// injectBridgeIdentity so the downstream pipeline — per-user MCP grants,
// per-agent memory backend, channel routing — keys off identical ctx values
// regardless of how the identity was authenticated.
//
// TenantVerified / SenderVerified gate the tenant and sender/channelType
// fields: only inject them when the source actually authenticated them. For
// the claude path these come from VerifyBridgeContext (the HMAC must cover
// them). For the agy path the port itself is the credential, so an identity
// minted into the session store is already trusted and sets both to true.
type ResolvedIdentity struct {
	AgentID     uuid.UUID
	UserID      string
	TenantID    string
	Channel     string
	ChatID      string
	PeerKind    string
	Workspace   string
	LocalKey    string
	SessionKey  string
	ChannelType string
	SenderID    string

	// DelegationID / DelegationInputs are the upstream delegation artifact
	// context. The claude path sets them only after the new-format signature
	// covering them verified; they are injected only together and only with an
	// agent/user identity.
	DelegationID     string
	DelegationInputs string

	// Subagent: see providers.BridgeContext.
	Subagent bool
	// UserTurn: see providers.BridgeContext.
	UserTurn bool

	TenantVerified bool
	SenderVerified bool
}

// injectBridgeIdentity injects the resolved identity into ctx using the exact
// same field set + gating + nil-guards as the legacy bridgeContextMiddleware
// inline block. It is the single source of truth for bridge ctx injection so
// the claude and agy paths stay bit-for-bit identical.
//
// Behaviour mirrored from the original block:
//   - AgentID is injected only when non-nil; when an agentStore is wired and the
//     row resolves, the agent key, memory backend, and shell deny groups are
//     propagated too (memory backend defaults to "db" for non-vault agents).
//   - UserID is injected when non-empty.
//   - TenantID is injected only when TenantVerified && it parses as a UUID.
//   - SenderID / ChannelType are injected only when SenderVerified (and non-empty).
//   - channel/chatID/peerKind are injected when non-empty.
//   - Workspace is injected only when an agent or user identity is present
//     (prevents unauthenticated path injection).
//   - localKey/sessionKey are injected when non-empty (routing, not security).
func injectBridgeIdentity(ctx context.Context, id ResolvedIdentity, agentStore store.AgentStore) context.Context {
	hasIdentity := id.AgentID != uuid.Nil || id.UserID != ""

	// Start from the default request budget so media tools (read_image/
	// read_audio/read_video) pass the budget guard even when the agent row cannot
	// be read. Overwritten below from the row. (Upstream bridgeContextMiddleware.)
	if hasIdentity {
		ctx = store.WithAgentContextWindow(ctx, config.DefaultContextWindow)
		ctx = store.WithAgentMaxTokens(ctx, config.DefaultMaxTokens)
	}

	if id.AgentID != uuid.Nil {
		ctx = store.WithAgentID(ctx, id.AgentID)

		// Inject per-agent shell deny group overrides so the exec tool
		// respects the same policy as the normal agent loop.
		if agentStore != nil {
			ag, err := agentStore.GetByIDUnscoped(ctx, id.AgentID)
			if err == nil && ag != nil {
				// Propagate the agent key so bridged session tools (sessions_list/
				// history/send) can resolve identity via ToolAgentKeyFromCtx. The MCP
				// bridge otherwise injects only the agent UUID, leaving the key empty
				// -> session tools fail with "agent context required".
				ctx = tools.WithToolAgentKey(ctx, ag.AgentKey)
				// As the agent loop does: the kind of agent decides which context
				// files (SOUL.md, AGENTS.md, ...) are a user's own and which are
				// shared by all its users and not theirs to change.
				ctx = store.WithAgentType(ctx, ag.AgentType)
				if ag.ParseSelfEvolve() {
					ctx = store.WithSelfEvolve(ctx, true)
				}
				// Propagate the per-agent memory backend ("db" | "vault")
				// so bridge memory tools (write_file/read_file/list_files/
				// memory_search/memory_get on MEMORY.md & the vault layout)
				// route to the SAME backend as the native agent loop. Without
				// this the bridge ctx carries no backend, MemoryBackendFromCtx
				// defaults to "db", and a vault-mode agent's memory writes
				// silently land in Postgres+KG instead of the Obsidian vault
				// file the per-turn auto-injector recalls from — so the saved
				// memory is never recalled. Mirrors resolver.go's RunContext
				// (ag.ParseMemoryBackend()); defaults to "db" so non-vault
				// agents are bit-for-bit unchanged.
				ctx = store.WithMemoryBackend(ctx, ag.ParseMemoryBackend())
				// Propagate the per-agent memory mode ("notebook" | "vault" |
				// "both") so bridge memory tools gate the SAME subsystems as the
				// native agent loop. Mirrors WithMemoryBackend above; defaults to
				// "both" so non-configured agents keep every subsystem active.
				ctx = store.WithMemoryMode(ctx, ag.ParseMemoryMode())
				// Propagate the agent's per-agent tool policy so the MCP bridge
				// enforces the same policy-filtered allowlist the normal agent
				// loop uses (bridge_server.go bridgeToolAllowed) instead of
				// exposing the legacy BridgeToolNames set unconditionally.
				ctx = tools.WithToolAgentPolicy(ctx, ag.ParseToolsConfig())
				groups := ag.ParseShellDenyGroups()
				if groups != nil {
					ctx = store.WithShellDenyGroups(ctx, groups)
				}
				// Overwrite the default budget with the agent's own settings.
				// Unset (0) columns keep the defaults the agent loop uses.
				if ag.ContextWindow > 0 {
					ctx = store.WithAgentContextWindow(ctx, ag.ContextWindow)
				}
				if ag.MaxTokens > 0 {
					ctx = store.WithAgentMaxTokens(ctx, ag.MaxTokens)
				}
			} else if err != nil {
				slog.Warn("mcp_bridge: agent lookup failed, using default request budget",
					"agent_id", id.AgentID, "err", err,
					"context_window", config.DefaultContextWindow, "max_tokens", config.DefaultMaxTokens)
			}
		}
	}
	if id.UserID != "" {
		ctx = store.WithUserID(ctx, id.UserID)
	}
	// Only inject tenant_id when the source verified it (HMAC level 1 for
	// claude; port-as-credential for agy). Fallback levels (pre-tenantID
	// sessions) must not trust unsigned tenant headers.
	if id.TenantVerified && id.TenantID != "" {
		if tid, err := uuid.Parse(id.TenantID); err == nil {
			ctx = store.WithTenantID(ctx, tid)
		}
	}
	// Inject sender identity + channel type only when the source verified them
	// (full HMAC tier for claude; port-as-credential for agy). Fallback tiers
	// must not trust unsigned X-Sender-ID / X-Channel-Type headers — forge
	// resistance, mirroring TenantVerified.
	if id.SenderVerified {
		ctx = tools.WithBridgeSenderVerified(ctx)
		if id.SenderID != "" {
			ctx = store.WithSenderID(ctx, id.SenderID)
		}
		if id.ChannelType != "" {
			ctx = tools.WithToolChannelType(ctx, id.ChannelType)
		}
	}

	// Inject channel routing context for tools like message, cron, etc.
	if id.Channel != "" {
		ctx = tools.WithToolChannel(ctx, id.Channel)
	}
	if id.ChatID != "" {
		ctx = tools.WithToolChatID(ctx, id.ChatID)
	}
	if id.PeerKind != "" {
		ctx = tools.WithToolPeerKind(ctx, id.PeerKind)
	}
	// Inject workspace so bridge tools (read_image, read_file, etc.) can resolve
	// paths. Only when agent/user context is present to prevent unauthenticated
	// path injection.
	if id.Workspace != "" && hasIdentity {
		ctx = tools.WithToolWorkspace(ctx, id.Workspace)
	}
	// Delegation artifact context (upstream): both halves, and only with an
	// agent/user identity.
	if id.DelegationID != "" && id.DelegationInputs != "" && hasIdentity {
		ctx = tools.WithDelegationID(ctx, id.DelegationID)
		ctx = tools.WithDelegationArtifactInputs(ctx, id.DelegationInputs)
	}
	// Routing context (localKey, sessionKey) is injected unconditionally like
	// channel/chatID. These are used for message routing (forum topics), not
	// security-sensitive operations. Without valid agent context, tool execution
	// will fail anyway.
	if id.LocalKey != "" {
		ctx = tools.WithToolLocalKey(ctx, id.LocalKey)
	}
	if id.UserTurn {
		ctx = tools.WithUserTurn(ctx)
	}
	if id.SessionKey != "" {
		ctx = tools.WithToolSessionKey(ctx, id.SessionKey)
	}

	return ctx
}
