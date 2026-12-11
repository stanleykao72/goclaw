package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// resolveActorUserID picks the user identifier used for per-user resource
// lookups (MCP credentials, RBAC grants, audit attribution) given the routing
// fields carried on a pipeline.RunInput / agent.RunRequest.
//
// Provisioner contract: per-user MCP credentials are keyed by the real
// external user id (= SenderID for Bitrix24, Telegram, etc.). The agent
// loop must look them up with the same key the provisioner used to store
// them, otherwise rows are missed and MCP tools silently disappear.
//
// The gateway consumer (cmd/gateway_consumer_normal.go) rewrites UserID in
// two scenarios where the original value would break per-actor lookups:
//
//  1. Group chats: UserID → "group:<channel>:<chatID>" composite (or
//     "guild:<guildID>:user:<senderID>" for Discord) so multiple users in
//     the same group share conversation memory and session state.
//  2. DM with merged contact: UserID → tenant_user UUID after sender has
//     been merged via ContactCollector.ResolveTenantUserID. Enables
//     per-user features cross-channel for the same human, but breaks
//     credential lookups keyed by external user id.
//
// Both rewrites are correct for *memory and tenant-user resolution*, but
// wrong for resources scoped per-actor:
//
//   - MCP credentials are minted per-user by channel provisioners and stored
//     with user_id = SenderID. Looking them up by the rewritten UserID always
//     misses the row.
//   - RBAC grants and audit attribution must reflect the real actor, not
//     the rewritten container — otherwise every action in a group or after
//     contact-merge looks identical to the policy engine.
//
// For channel provisioners that always key by SenderID regardless of
// DM/group/merge state (Bitrix24, LINE WORKS), we MUST always prefer SenderID.
// Without the channelType discriminator, DMs with merged contacts hit the
// "return userID" branch and silently lose MCP creds.
//
// Other channels (Telegram, Slack, Discord, Zalo) currently do not
// provision per-user MCP credentials, so for them the helper retains the
// previous group-rewrite recovery semantics. When those channels later
// add per-user MCP integrations they can register their type here.
//
// Synthetic ticker / notification senders carry empty SenderID. They do
// not own per-user credentials, so the function falls back to UserID and
// the lookup returns nil safely either way.
//
// The implementation lives in internal/mcp (mcpbridge.ResolveActorUserID) so
// the native agent loop and the bridge force-route path share one definition
// and cannot drift (docs/26 §11 §2.6, §11.S step 0). This is a thin wrapper.
func resolveActorUserID(userID, senderID, peerKind, channelType string) string {
	return mcpbridge.ResolveActorUserID(userID, senderID, peerKind, channelType)
}

// Channel types whose per-user MCP credentials are owned by the sender's
// channel identity, not by the (rewritten) routing id. Literals instead of
// channels.Type* to keep the agent package free of a channels import.
const (
	credChannelLineWorks = "lineworks"
	credChannelLine      = "line"
)

// mcpCredentialActor is the identity under which one request looks up
// per-user MCP credentials.
type mcpCredentialActor struct {
	// UserID is the credential owner key (cache key and store lookup key).
	UserID string
	// BoundSender is true when the sender is a known, bound identity, decided
	// from the request alone and never from the credential lookup result, so a
	// deleted credential still reads as "bound but missing".
	BoundSender bool
	// Kind names the identity class for logs; never the identity value.
	Kind string
}

// credentialActor picks the credential owner for a request on the native loop.
//
// LINE WORKS and LINE official account use the bridge path's actor identity
// (ResolveActorUserID): the sender, in DMs, in groups and after a contact
// merge. CredentialUserIDFromContext is NOT consulted for them because it
// falls back to the group composite and to the merged tenant-user UUID, which
// never match the credential rows autobind stores under lineworks:<uid>.
// Every other channel keeps the existing lookup (CredentialUserID from ctx,
// then resolveActorUserID), including group-owned credentials.
func credentialActor(ctx context.Context, userID, senderID, peerKind, channelType string) mcpCredentialActor {
	switch channelType {
	case credChannelLineWorks, credChannelLine:
		actor := mcpCredentialActor{UserID: resolveActorUserID(userID, senderID, peerKind, channelType), Kind: "unbound_sender"}
		// LINE WORKS senders reaching the agent passed the autobind gate, so a
		// "lineworks:<uid>" sender is a bound staff identity. LINE official
		// account senders are the public and stay unbound for logging.
		if uid, ok := strings.CutPrefix(senderID, "lineworks:"); channelType == credChannelLineWorks && ok &&
			strings.TrimSpace(uid) != "" && actor.UserID == senderID {
			actor.BoundSender = true
			actor.Kind = "lineworks_sender"
		}
		return actor
	}
	id := store.CredentialUserIDFromContext(ctx)
	if id == "" {
		id = resolveActorUserID(userID, senderID, peerKind, channelType)
	}
	return mcpCredentialActor{UserID: id, Kind: "other_channel"}
}

// getUserMCPTools returns per-user MCP tools for servers requiring user credentials.
// Tools are cached per-user in mcpUserTools sync.Map and their NAMES added to the "mcp"
// tool group; the tool objects are deliberately NOT registered in the shared registry
// (cross-user identity leak — see inline note below). The returned slice is passed to
// buildFilteredTools so the defs surface to the LLM; execution resolves per-actor via
// executeToolForActor → mcpUserTools. On first call for a user, connections are
// established via pool.AcquireUser() and BridgeTools created.
func (l *Loop) getUserMCPTools(ctx context.Context, userID string) []tools.Tool {
	return l.getUserMCPToolsAs(ctx, mcpCredentialActor{UserID: userID, Kind: "other_channel"})
}

// getUserMCPToolsAs is getUserMCPTools with the actor's identity class, used
// to log a skipped credential server at Info for bound senders.
func (l *Loop) getUserMCPToolsAs(ctx context.Context, actor mcpCredentialActor) []tools.Tool {
	userID := actor.UserID
	if len(l.mcpUserCredSrvs) == 0 || l.mcpPool == nil || l.mcpStore == nil || userID == "" {
		if userID == "" && len(l.mcpUserCredSrvs) > 0 {
			slog.Debug("mcp.user_tools_skipped", "reason", "empty_user_id", "servers", len(l.mcpUserCredSrvs))
		}
		return nil
	}

	if cached, ok := l.mcpUserTools.Load(userID); ok {
		cachedTools := cached.([]tools.Tool)
		// Check if any cached tool's connection was evicted by pool.
		// If so, clear cache and re-acquire connections.
		allConnected := true
		for _, t := range cachedTools {
			if bt, ok := t.(interface{ IsConnected() bool }); ok && !bt.IsConnected() {
				allConnected = false
				break
			}
		}
		if allConnected {
			return cachedTools
		}
		l.mcpUserTools.Delete(userID)
		slog.Debug("mcp.user_tools_stale", "user", userID, "reason", "pool_evicted")
	}

	var userTools []tools.Tool
	for _, info := range l.mcpUserCredSrvs {
		srv := info.Server

		// OAuth-active servers authenticate ONLY via the user's OAuth token. Static
		// per-user credentials (api_key/headers/env) are deliberately NOT consulted for
		// them — otherwise a user who set static creds but never authorized OAuth could
		// call tools, bypassing OAuth entirely.
		oauthActive := false
		if len(srv.Settings) > 0 {
			var settingsObj struct {
				OAuth struct {
					AuthType string `json:"auth_type"`
				} `json:"oauth"`
			}
			_ = json.Unmarshal(srv.Settings, &settingsObj)
			oauthActive = settingsObj.OAuth.AuthType == "oauth"
		}

		// Static per-user credentials — only for NON-OAuth servers.
		var uc *store.MCPUserCredentials
		hasStaticCreds := false
		if !oauthActive {
			if c, e := l.mcpStore.GetUserCredentials(ctx, srv.ID, userID); e == nil && c != nil &&
				(c.APIKey != "" || len(c.Headers) > 0 || len(c.Env) > 0) {
				uc = c
				hasStaticCreds = true
			}
		}
		hasOAuthCreds := oauthActive && l.mcpOAuthTokenProvider != nil

		if !hasStaticCreds && !hasOAuthCreds {
			// A bound sender with no credential is an operator-visible fault
			// (deleted or never provisioned); unbound senders (public LINE
			// users) are routine and stay at Debug. No identity value is logged.
			if actor.BoundSender {
				slog.Info("mcp.user_credentials_missing", "agent", l.id, "server", srv.Name,
					"actor_kind", actor.Kind, "oauth", oauthActive)
			} else {
				slog.Debug("mcp.user_credentials_missing", "agent", l.id, "server", srv.Name,
					"actor_kind", actor.Kind, "oauth", oauthActive)
			}
			continue
		}

		// Resolve the per-user BridgeTools via the shared helper (docs/26
		// §11 §2.6, §11.S step 8). The cred merge, OAuth token injection (skip
		// when no token), AcquireUser, release-before-build, 401 self-heal
		// (static cred purge / OAuth cache eviction) and grant filtering live in
		// mcpbridge.BuildUserCredServerToolsOAuth so the native loop and the
		// bridge force-route path share ONE definition and cannot drift.
		var oauthProvider mcpbridge.OAuthTokenProvider
		if hasOAuthCreds {
			oauthProvider = l.mcpOAuthTokenProvider
		}
		userTools = append(userTools,
			mcpbridge.BuildUserCredServerToolsOAuth(ctx, l.mcpStore, l.mcpPool, l.mcpGrantChecker, l.tenantID, info, userID, uc, oauthProvider)...)
	}

	if len(userTools) > 0 {
		l.mcpUserTools.Store(userID, userTools)
		// Update "mcp" tool group so policy expansion via alsoAllow includes
		// per-user tools. MergeToolGroup is additive — safe for concurrent users.
		var names []string
		for _, t := range userTools {
			names = append(names, t.Name())
		}
		l.registry.MergeToolGroup("mcp", names)
		slog.Info("mcp.user_tools_loaded", "user", userID, "tools", len(userTools))
	}
	return userTools
}

// executeToolForActor resolves a tool by name with per-user isolation.
//
// For per-user MCP tools (cached in mcpUserTools by actorUserID), we MUST
// resolve from the user's own slice so the BridgeTool used carries that
// user's MCP api_key + pool connection. Resolving via the shared registry
// alone leaks the first user's BridgeTool to every subsequent user.
//
// Fallback to shared registry for non-MCP tools (memory, web, exec, etc.)
// and for cases where actorUserID has no per-user tools (synthetic events,
// non-Bitrix channels without per-user provisioning).
func (l *Loop) executeToolForActor(
	ctx context.Context,
	name string,
	args map[string]any,
	channel, chatID, peerKind, sessionKey, actorUserID string,
) *tools.Result {
	if actorUserID != "" {
		if cached, ok := l.mcpUserTools.Load(actorUserID); ok {
			for _, t := range cached.([]tools.Tool) {
				if t.Name() != name {
					continue
				}
				// Apply ContextualTool / PeerKindAware setters if supported.
				if ct, ok := t.(tools.ContextualTool); ok {
					ct.SetContext(channel, chatID)
				}
				if pa, ok := t.(tools.PeerKindAware); ok {
					pa.SetPeerKind(peerKind)
				}
				return t.Execute(ctx, args)
			}
		}
	}
	return l.tools.ExecuteWithContext(ctx, name, args, channel, chatID, peerKind, sessionKey, nil)
}
