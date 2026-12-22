package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// bridgeSessionListenerPath is the path the per-session loopback listener
// serves the bridge on. It matches the shared /mcp/bridge route so the agy
// global config can use an identical path shape (only the port differs).
const bridgeSessionListenerPath = "/mcp/bridge"

// BridgeSessionListeners starts one dedicated 127.0.0.1 loopback listener per
// agy session — the core of variant 2 of the bridge design. The bound port IS
// the identity binding: each listener injects a single fixed ResolvedIdentity
// (via the shared injectBridgeIdentity helper) before delegating to the SAME
// bridge handler the claude /mcp/bridge route uses. No per-user secret is ever
// written to a shared file or passed on a command line; the only credential on
// the wire is the shared gateway bearer token, which the per-session listener
// re-checks via tokenAuthMiddleware.
type BridgeSessionListeners struct {
	bridgeHandler http.Handler
	token         string
	agentStore    store.AgentStore
	limits        func() mcpbridge.AgyLimits // read when a session starts

	// mu guards listeners + nextID. listeners tracks every live per-session
	// loopback srv keyed by a monotonic handle so CloseAll (gateway shutdown)
	// can tear them all down even if a provider leaked one. Each Start adds an
	// entry; the returned closer removes + shuts down its own entry exactly once.
	mu        sync.Mutex
	listeners map[uint64]*bridgeListener
	nextID    uint64
}

// bridgeListener is a session's listener and the number of its requests not
// answered yet.
type bridgeListener struct {
	srv      *http.Server
	inFlight atomic.Int64
}

// NewBridgeSessionListeners builds a manager bound to the shared bridge handler,
// the gateway bearer token, and the agent store (needed so injected identities
// pick up the per-agent key / memory backend / shell deny groups). The handler
// and token are the same instances the claude /mcp/bridge route uses; this
// manager only fronts them with per-session identity injection. limits says what
// agy may use; nil allows no external server.
func NewBridgeSessionListeners(bridgeHandler http.Handler, token string, agentStore store.AgentStore, limits func() mcpbridge.AgyLimits) *BridgeSessionListeners {
	if limits == nil {
		limits = func() mcpbridge.AgyLimits { return mcpbridge.AgyLimits{} }
	}
	return &BridgeSessionListeners{
		limits:        limits,
		bridgeHandler: bridgeHandler,
		token:         token,
		agentStore:    agentStore,
		listeners:     make(map[uint64]*bridgeListener),
	}
}

// Start binds a fresh ephemeral 127.0.0.1:0 listener whose handler injects id
// into the request context and delegates to the shared bridge handler. It
// returns the bound URL (http://127.0.0.1:<port>/mcp/bridge) for the session to
// connect to, plus a closer that stops the listener. The bearer token is still
// required on every request (tokenAuthMiddleware) — the port carries no secret,
// it only binds identity.
//
// CONCURRENCY (probe 2026-06-22, agy v1.0.10 — MEASURED): the per-session URL is
// written into agy's SHARED global ~/.gemini/config/mcp_config.json by the
// provider just before launch. agy reads that config ONLY at process startup and
// snapshots its MCP server set then — it does NOT re-read on mtime/content change
// mid-session (probe: turn 1 config→server A; overwrite config→server B; turn 2
// in the SAME agy stayed connected to A, B never received an initialize). So
// OVERLAPPING live sessions are SAFE on the shared file: each agy binds its own
// per-session loopback URL at launch, and a later overwrite by another session
// does not affect an already-connected agy. Each port stays bound to a SINGLE
// fixed identity and its closer tears the port down at session end (fails CLOSED:
// a torn-down port refuses connection; the bearer is still required). agy has no
// mid-session config reload and no --mcp-config flag today — see
// docs/agy-bridge-design.md.
func (m *BridgeSessionListeners) Start(id ResolvedIdentity) (url string, closer func() error, err error) {
	return m.start(id.Subagent, func() (ResolvedIdentity, bool) { return id, true })
}

// start is Start with the identity read per request. false from current means
// nobody is asking: tools may be listed, none called.
func (m *BridgeSessionListeners) start(subagent bool, current func() (ResolvedIdentity, bool)) (url string, closer func() error, err error) {
	// 127.0.0.1 only: never expose the per-session listener off-host.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("bridge session listener: %w", err)
	}

	limits := m.limits()
	limits.Subagent = subagent
	l := &bridgeListener{}
	mux := http.NewServeMux()
	mux.Handle(bridgeSessionListenerPath, tokenAuthMiddleware(m.token,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			l.inFlight.Add(1)
			defer l.inFlight.Add(-1)
			id, asking := current()
			if !asking {
				if reqID, refused := toolCall(r); refused {
					// A protocol error, not an HTTP one, keeps agy connected.
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(mcp.NewJSONRPCError(mcp.NewRequestId(reqID), mcp.INVALID_REQUEST,
						"no one is asking: no turn is running", nil))
					return
				}
			}
			ctx := injectBridgeIdentity(r.Context(), id, m.agentStore)
			// The port vouches for the channel type even when no person is
			// behind the run, and tools need it to keep to the conversation.
			if id.ChannelType != "" {
				ctx = tools.WithToolChannelType(ctx, id.ChannelType)
			}
			ctx = mcpbridge.WithAgyLimits(ctx, limits)
			m.bridgeHandler.ServeHTTP(w, r.WithContext(ctx))
		}),
	))

	srv := &http.Server{Handler: mux}
	l.srv = srv

	// Track the server so CloseAll (gateway shutdown) can reclaim it even if the
	// provider never calls the returned closer (crash/leak). The closer removes
	// its own entry so a normal session teardown doesn't grow the map.
	m.mu.Lock()
	handle := m.nextID
	m.nextID++
	m.listeners[handle] = l
	m.mu.Unlock()

	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			// Listener died unexpectedly; the session will fail its next request
			// and can be torn down by the caller. Nothing to recover here.
			_ = serveErr
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	url = fmt.Sprintf("http://127.0.0.1:%d%s", port, bridgeSessionListenerPath)

	var closeOnce sync.Once
	closer = func() error {
		var shutErr error
		closeOnce.Do(func() {
			m.mu.Lock()
			delete(m.listeners, handle)
			m.mu.Unlock()
			shutErr = shutdownBridgeListener(l)
		})
		return shutErr
	}
	return url, closer, nil
}

// StartForBridgeContext is the agy-provider-facing entry point. It maps a
// providers.BridgeContext (built from the request Options Opt* keys by the agy
// CLI provider) into a ResolvedIdentity and starts a per-session loopback
// listener bound to it. TenantVerified and SenderVerified are forced true: in
// variant 2 the loopback PORT is the credential, so an identity goclaw mints for
// a session it itself launched is trusted by construction (mirrors the deleted
// BridgeSessionStore.Issue semantics). A non-parsable AgentID is left uuid.Nil
// so injectBridgeIdentity simply skips agent injection (same as the claude
// path's guard) rather than failing the launch.
//
// *BridgeSessionListeners therefore satisfies the providers.AgyBridgeListeners
// interface structurally; the agy provider depends only on that interface, never
// on the gateway package, so no import cycle is introduced.
func (m *BridgeSessionListeners) StartForBridgeContext(bc providers.BridgeContext, sessionKey string) (url string, closer func() error, err error) {
	base := identityFor(bc, sessionKey)
	if bc.Turn == nil {
		return m.Start(base)
	}
	return m.start(base.Subagent, func() (ResolvedIdentity, bool) {
		if now, running := bc.Turn.Get(); running {
			return identityFor(now, sessionKey), true
		}
		idle := base
		idle.SenderID, idle.SenderVerified = "", false
		return idle, false
	})
}

// toolCall reports whether r may call a tool, and its request id. The body is
// put back.
func toolCall(r *http.Request) (id any, calls bool) {
	if r.Method != http.MethodPost {
		return nil, false
	}
	body, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var msg struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	// A batch does not decode here, so it counts as a call.
	if err != nil || json.Unmarshal(body, &msg) != nil {
		return nil, true
	}
	return msg.ID, msg.Method == string(mcp.MethodToolsCall)
}

// identityFor is whom a request from the process serving bc acts as.
func identityFor(bc providers.BridgeContext, sessionKey string) ResolvedIdentity {
	id := ResolvedIdentity{
		UserID:      bc.UserID,
		TenantID:    bc.TenantID,
		Channel:     bc.Channel,
		ChatID:      bc.ChatID,
		PeerKind:    bc.PeerKind,
		Workspace:   bc.Workspace,
		LocalKey:    bc.LocalKey,
		SessionKey:  sessionKey,
		ChannelType: bc.ChannelType,
		SenderID:    bc.SenderID,
		Subagent:    bc.Subagent,
		UserTurn:    bc.UserTurn,
		// goclaw mints this identity for a session it launched: the port is the
		// credential, so tenant + sender are trusted on issuance.
		TenantVerified: true,
		// A group run nobody asked for (an announcement, a ticker) has no
		// person: it gets no one's own tools.
		SenderVerified: bc.PeerKind != "group" || (bc.SenderID != "" && !bus.IsInternalSender(bc.SenderID)),
	}
	if bc.AgentID != "" {
		if aid, perr := uuid.Parse(bc.AgentID); perr == nil {
			id.AgentID = aid
		}
	}
	return id
}

// CloseAll shuts down every per-session listener still tracked by the manager.
// Called from gateway shutdown so abandoned/leaked per-session ports (e.g. from
// a provider that crashed before reaping) are reclaimed. Safe to call multiple
// times and concurrently with per-session closers; each srv.Shutdown is
// idempotent and the map is drained under the lock.
func (m *BridgeSessionListeners) CloseAll() {
	m.mu.Lock()
	ls := make([]*bridgeListener, 0, len(m.listeners))
	for h, l := range m.listeners {
		ls = append(ls, l)
		delete(m.listeners, h)
	}
	m.mu.Unlock()

	for _, l := range ls {
		_ = shutdownBridgeListener(l)
	}
}

// shutdownBridgeListener stops a session's listener. Shutdown waits for open
// connections: an event stream agy keeps open does not end by itself, and one
// that has not sent a request counts as idle only after 5 s. What is still open
// after the time limit is closed; the log says how many requests were still
// being answered, whose callers get no result.
func shutdownBridgeListener(l *bridgeListener) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := l.srv.Shutdown(ctx); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	slog.Warn("bridge session listener: connections still open after the time limit, closing them",
		"requests_in_flight", l.inFlight.Load())
	return l.srv.Close()
}

// agyLimits reads what agy may use from the configuration.
func (s *Server) agyLimits() mcpbridge.AgyLimits {
	return mcpbridge.AgyLimits{
		ExternalServers: s.cfg.Providers.AgyCLI.ExternalMCPServers(),
		ExternalTools:   s.cfg.Providers.AgyCLI.BridgeMCPTools,
		CronCommands:    s.cfg.Cron.CommandEnabled,
		SensitiveModels: s.cfg.Providers.AgyCLI.SensitiveModels,

		ExtraReadTools:    s.cfg.Providers.AgyCLI.ExtraReadTools,
		ExtraWriteTools:   s.cfg.Providers.AgyCLI.ExtraWriteTools,
		ExtraPartnerTools: s.cfg.Providers.AgyCLI.ExtraPartnerTools,
		WritableModels:    s.cfg.Providers.AgyCLI.WritableModels,
	}
}

// warnAgyAllowedOutsideLists says which tools the configuration lets agy use
// that act as the connection's account: the gateway names the person only for
// the writing tools it knows.
func warnAgyAllowedOutsideLists(l mcpbridge.AgyLimits) {
	if len(l.WritableModels) == 0 {
		slog.Info("agy bridge: providers.agy_cli.writable_models is not set, so agy does not get create_records, write_records or upload_attachment")
	}
	for _, tool := range mcpbridge.AgyAllowedOutsideLists(l) {
		slog.Warn("agy bridge: an allowed tool is used without naming the person; it acts as the connection's account", "tool", tool)
	}
}
