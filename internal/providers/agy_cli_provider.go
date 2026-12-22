package providers

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

// agy_cli_provider.go bridges goclaw's Provider interface to a persistent
// interactive agy ("Google Antigravity CLI") session.
//
// THE CRITICAL CONSTRAINT (Phase 0, agy v1.0.10): "agy --print" has NO
// cross-turn memory — every --print invocation is a fresh conversation and
// --conversation/-c do NOT replay prior context. The ONLY way to get multi-turn
// memory is to keep ONE live interactive agy process open (an agycli.Session,
// driven over tmux) and feed every subsequent turn into the SAME process.
//
// Therefore this provider keeps a map of live sessions keyed by the goclaw
// session_key (OptSessionKey). The system prompt is delivered out-of-band: it is
// written to <workdir>/GEMINI.md at session creation (see
// agycli.SessionOptions.SystemPrompt), which agy auto-reads as system/context
// instructions and FOLLOWS without echoing. It is NOT concatenated into any turn
// prompt — agy's --print path has no system/user separation and would otherwise
// echo the whole system prompt back as user content. Every turn therefore sends
// only the user message; the live agy process remembers earlier turns. An empty
// session_key yields a per-call ephemeral session that is Closed at the end of
// that call.
//
// agy is NOT a token-streaming engine — it renders a TUI and we salvage the
// final answer once the turn reaches the ready footer. ChatStream therefore
// buffers the whole answer and emits it as a single chunk, then a Done chunk.

// AgyCLIProviderName is the default registry name for the agy CLI provider.
// Exported so cmd/gateway can look the provider up after construction (to wire
// the per-session bridge once BuildMux has built the listeners) without
// duplicating the literal.
const AgyCLIProviderName = "agy-cli"

const (
	// agyCLIDefaultName is the provider identifier used as the registry key suffix.
	agyCLIDefaultName = AgyCLIProviderName
	// agyCLIDefaultModel is the default model passed to agy at session launch.
	agyCLIDefaultModel = "gemini-3-pro"
	// agyCLIDefaultIdleTTL is how long a live session may sit unused before the
	// background reaper closes it. agy holds a real process + tmux session, so we
	// reap idle ones to bound resource use.
	agyCLIDefaultIdleTTL = 15 * time.Minute
	// agyCLIDefaultBinary is the fallback binary name when cliPath is empty.
	agyCLIDefaultBinary = "agy"
	// agyCLIReapInterval is how often the background reaper scans for idle sessions.
	agyCLIReapInterval = 1 * time.Minute
	// agyCLIMaxContextWindow is the advertised default context window for agy/gemini.
	agyCLIMaxContextWindow = 1_000_000
	// agyCLITokenizerID maps to the tokencount package for rough sizing.
	agyCLITokenizerID = "cl100k_base"
)

// agySession is the minimal slice of *agycli.Session this provider drives. It is
// an interface purely so unit tests can inject a fake that records prompts and
// returns canned TurnResults without spawning a real agy process / tmux.
type agySession interface {
	SendPrompt(ctx context.Context, text string) (agycli.TurnResult, error)
	Close() error
}

// AgyBridgeListeners is the gateway-side per-session loopback bridge manager,
// reduced to the single method the agy provider needs. It is an interface so the
// provider depends only on this contract — never on the gateway package — which
// avoids an import cycle (gateway imports providers). *gateway.BridgeSessionListeners
// satisfies it structurally via its StartForBridgeContext method.
//
// StartForBridgeContext binds a fresh 127.0.0.1 loopback port to the identity in
// bc (variant 2: port == identity), returning the bridge URL the agy session
// should connect to plus a closer that tears the port down when the session ends.
type AgyBridgeListeners interface {
	StartForBridgeContext(bc BridgeContext, sessionKey string) (url string, closer func() error, err error)
}

// sessionEntry holds one live agy session plus its bookkeeping. mu serializes
// concurrent turns on the SAME session (overlapping send-keys would interleave);
// lastUsed drives idle eviction. The system prompt is delivered via GEMINI.md at
// session creation (not per turn), so no first-turn bookkeeping is needed here.
//
// bridgeCloser, when non-nil, tears down the per-session loopback bridge listener
// bound to this session's identity. It is invoked exactly once on session
// Close/reap so the 127.0.0.1 port is reclaimed when the agy process ends.
type sessionEntry struct {
	sess         agySession
	mu           sync.Mutex
	lastUsed     time.Time
	spent        bool // not to be used again: a turn timed out or failed
	bridgeCloser func() error
	release      func() // gives the work directory back, may be nil
	// turn is nil for a process that serves one call only.
	turn  *BridgeTurn
	scope sessionScope
}

// sessionScope is what decides which files and records a process has had in
// front of it. A turn with another one gets a new process: who is asking is
// passed per turn, but what agy has already read stays with it.
type sessionScope struct{ agentID, tenantID, workspace string }

func scopeOf(bc BridgeContext) sessionScope {
	return sessionScope{bc.AgentID, bc.TenantID, bc.Workspace}
}

// closeEntry closes the live agy session and tears down its per-session bridge
// listener (if any). Both are attempted regardless of the other's error so a
// failing session Close never leaks the loopback port. The first non-nil error
// is returned.
func closeEntry(entry *sessionEntry) error {
	var firstErr error
	if entry.sess != nil {
		if err := entry.sess.Close(); err != nil {
			firstErr = err
		}
	}
	if entry.bridgeCloser != nil {
		if err := entry.bridgeCloser(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if entry.release != nil {
		entry.release()
	}
	return firstErr
}

// launchWait is how long a call waits for the launches before its own.
var launchWait = 90 * time.Second

// AgyCLIProvider implements Provider by driving persistent interactive agy
// sessions (one per goclaw session_key) so multi-turn memory works.
type AgyCLIProvider struct {
	name            string // provider name (default: "agy-cli")
	cliPath         string // path to agy binary (default: "agy")
	defaultModel    string // default model alias (default: "gemini-3-pro")
	baseWorkDir     string // base dir for per-session agy workspaces
	sandbox         bool   // launch agy with --sandbox
	skipPermissions bool   // launch agy with --dangerously-skip-permissions
	idleTTL         time.Duration

	mu       sync.Mutex // protects the sessions map + workdir creation
	sessions map[string]*sessionEntry
	// restarted holds keys whose agy process was dropped mid-conversation: the
	// first reply from the next one says it starts afresh.
	restarted sync.Map

	// bridge, when non-nil, wires per-session goclaw MCP bridge access for each
	// agy session: createEntry mints a per-session loopback listener bound to the
	// session's identity and writes the corresponding bridge entry into agy's
	// global MCP config just before launch. gatewayToken is the shared bearer
	// written into that (static-shape) config entry. nil bridge => no MCP bridge
	// (agy uses whatever is already in its global config), preserving the prior
	// behaviour bit-for-bit.
	bridge       AgyBridgeListeners
	gatewayToken string
	bridgeDenied []string // bridge tools refused besides agycli.BridgeToolsDenied

	// writeBridgeConfig writes the goclaw-bridge entry into agy's global MCP
	// config and returns the config path. Injectable for tests so unit tests can
	// assert the written shape against an AGY_CONFIG_DIR temp dir (and never touch
	// real ~/.gemini). The default calls agycli.MergeAgyMCPConfig.
	writeBridgeConfig func(servers map[string]any) (string, error)

	// newSession is the session factory, injectable for tests. The default wraps
	// agycli.NewSession (which takes binary as its 2nd arg) by closing over cliPath.
	newSession func(ctx context.Context, opts agycli.SessionOptions) (agySession, error)

	closed    chan struct{} // closed by Close() to stop the reaper
	launching chan struct{} // held while the shared MCP config is written and an agy reads it
	// subagentLaunch is held by a subagent in line for launching: no more than one
	// of them is ever ahead of a person's conversation.
	subagentLaunch chan struct{}
	keyless        sync.Map  // work directories in use by calls without a session
	closeOnce      sync.Once // makes Close idempotent
}

// AgyCLIOption configures the provider.
type AgyCLIOption func(*AgyCLIProvider)

// WithAgyCLIName overrides the provider name (default: "agy-cli").
func WithAgyCLIName(name string) AgyCLIOption {
	return func(p *AgyCLIProvider) {
		if name != "" {
			p.name = name
		}
	}
}

// WithAgyCLIModel sets the default model alias.
func WithAgyCLIModel(model string) AgyCLIOption {
	return func(p *AgyCLIProvider) {
		if model != "" {
			p.defaultModel = model
		}
	}
}

// WithAgyCLIWorkDir sets the base work directory for per-session workspaces.
func WithAgyCLIWorkDir(dir string) AgyCLIOption {
	return func(p *AgyCLIProvider) {
		if dir != "" {
			p.baseWorkDir = dir
		}
	}
}

// WithAgyCLISandbox toggles launching agy with --sandbox.
func WithAgyCLISandbox(v bool) AgyCLIOption {
	return func(p *AgyCLIProvider) {
		p.sandbox = v
	}
}

// WithAgyCLISkipPermissions toggles launching agy with --dangerously-skip-permissions.
func WithAgyCLISkipPermissions(v bool) AgyCLIOption {
	return func(p *AgyCLIProvider) {
		p.skipPermissions = v
	}
}

// WithAgyCLIIdleTTL sets how long an idle live session is kept before the reaper
// closes it. Non-positive values are ignored (the default is retained).
func WithAgyCLIIdleTTL(d time.Duration) AgyCLIOption {
	return func(p *AgyCLIProvider) {
		if d > 0 {
			p.idleTTL = d
		}
	}
}

// WithAgyCLIBridge wires per-session goclaw MCP bridge access. listeners is the
// gateway's per-session loopback bridge manager (variant 2: port == identity);
// gatewayToken is the shared bearer written into agy's global MCP config entry.
// When listeners is nil the option is a no-op and the provider behaves exactly as
// before (no bridge). Threaded in by cmd/gateway after BuildMux constructs the
// listeners (it is nil until then), so this is applied via a setter at runtime
// rather than only at construction — see SetBridge.
func WithAgyCLIBridge(listeners AgyBridgeListeners, gatewayToken string) AgyCLIOption {
	return func(p *AgyCLIProvider) {
		p.bridge = listeners
		p.gatewayToken = gatewayToken
	}
}

// DenyBridgeTools turns off further bridge tools for agy sessions started from
// now on, such as cron on a gateway whose cron jobs may be shell commands.
func (p *AgyCLIProvider) DenyBridgeTools(names ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bridgeDenied = append(p.bridgeDenied, names...)
}

// SetBridge wires the per-session bridge after construction. The agy provider is
// registered before the gateway's BridgeSessionListeners exists (it is built in
// BuildMux), so cmd/gateway calls this once the manager is available. Passing a
// nil listeners leaves the provider bridge-less.
func (p *AgyCLIProvider) SetBridge(listeners AgyBridgeListeners, gatewayToken string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bridge = listeners
	p.gatewayToken = gatewayToken
}

// withAgyCLISessionFactory injects a custom session factory (test-only seam).
func withAgyCLISessionFactory(f func(ctx context.Context, opts agycli.SessionOptions) (agySession, error)) AgyCLIOption {
	return func(p *AgyCLIProvider) {
		if f != nil {
			p.newSession = f
		}
	}
}

// withAgyCLIWriteBridgeConfig injects a custom bridge-config writer (test-only
// seam) so tests can capture the servers map passed at launch without touching
// the real agy config dir.
func withAgyCLIWriteBridgeConfig(f func(servers map[string]any) (string, error)) AgyCLIOption {
	return func(p *AgyCLIProvider) {
		if f != nil {
			p.writeBridgeConfig = f
		}
	}
}

// NewAgyCLIProvider creates a provider that drives persistent interactive agy
// sessions. cliPath == "" defaults to "agy".
func NewAgyCLIProvider(cliPath string, opts ...AgyCLIOption) *AgyCLIProvider {
	if cliPath == "" {
		cliPath = agyCLIDefaultBinary
	}
	p := &AgyCLIProvider{
		name:         agyCLIDefaultName,
		cliPath:      cliPath,
		defaultModel: agyCLIDefaultModel,
		baseWorkDir:  defaultCLIWorkDir(),
		idleTTL:      agyCLIDefaultIdleTTL,
		sessions:     make(map[string]*sessionEntry),
		closed:       make(chan struct{}),
		launching:    make(chan struct{}, 1),

		subagentLaunch: make(chan struct{}, 1),
	}
	// Default factory: wrap agycli.NewSession, closing over the resolved binary.
	p.newSession = func(ctx context.Context, so agycli.SessionOptions) (agySession, error) {
		return agycli.NewSession(ctx, p.cliPath, so)
	}
	// Default bridge-config writer: agy's global ~/.gemini/config/mcp_config.json
	// (AGY_CONFIG_DIR-overridable). Injectable so tests assert the written shape
	// against a temp dir without touching real ~/.gemini.
	p.writeBridgeConfig = agycli.MergeAgyMCPConfig
	for _, opt := range opts {
		opt(p)
	}
	go p.reapLoop()
	return p
}

func (p *AgyCLIProvider) Name() string         { return p.name }
func (p *AgyCLIProvider) DefaultModel() string { return p.defaultModel }

// Capabilities implements CapabilitiesAware. agy is a TUI-driven coding agent:
// it does not token-stream, does not surface tool calls to us as structured
// ToolCalls, and we do not feed it images. So everything is false except the
// context-window / tokenizer hints.
func (p *AgyCLIProvider) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Streaming:        false,
		ToolCalling:      false,
		StreamWithTools:  false,
		Thinking:         false,
		Vision:           false,
		CacheControl:     false,
		MaxContextWindow: agyCLIMaxContextWindow,
		TokenizerID:      agyCLITokenizerID,
	}
}

// Chat runs one turn against the agy session for the request's session_key and
// returns the final response. See the file header for the multi-turn model.
func (p *AgyCLIProvider) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	return p.runTurn(ctx, req, nil)
}

// ChatStream runs one turn like Chat, but emits the (already-complete) answer as
// a single content chunk followed by a Done chunk. agy is NOT a token-streaming
// engine — the answer is salvaged from the TUI only once the turn finishes, so
// "streaming" here is buffer-and-emit, not incremental.
func (p *AgyCLIProvider) ChatStream(ctx context.Context, req ChatRequest, onChunk func(StreamChunk)) (*ChatResponse, error) {
	resp, err := p.runTurn(ctx, req, onChunk)
	if err != nil {
		return nil, err
	}
	if onChunk != nil {
		onChunk(StreamChunk{Content: resp.Content})
		onChunk(StreamChunk{Done: true})
	}
	return resp, nil
}

// runTurn is the shared core of Chat/ChatStream. onChunk is unused for content
// emission here (ChatStream emits after the full answer is known); it is threaded
// only to keep the call sites symmetric.
func (p *AgyCLIProvider) runTurn(ctx context.Context, req ChatRequest, _ func(StreamChunk)) (*ChatResponse, error) {
	systemPrompt, userMsg, _, _ := extractFromMessages(req.Messages)
	sessionKey := extractStringOpt(req.Options, OptSessionKey)

	// Build the bridge identity from the SAME Opt* keys the claude path uses
	// (agent/user/tenant/channel/chat/peer/workspace/local-key/sender/channel-type).
	// It is consumed only when a bridge is wired. A kept session gets it anew
	// each turn, from the moment its message is typed. A call agy issues after
	// that for an earlier turn cannot be told apart and runs as this one: a
	// known limitation.
	bc := bridgeContextFromOpts(req.Options)
	if who, ok := req.Options[OptCallerIdentity].(map[string]any); ok && sessionKey == "" {
		bc = bridgeContextFromOpts(who)
		bc.Subagent = true
	}

	model := req.Model
	if model == "" {
		model = p.defaultModel
	}

	// Empty session_key => ephemeral session: create, use once, close at end. The
	// system prompt from THIS call is written to the session's GEMINI.md at creation.
	if sessionKey == "" {
		entry, err := p.createEntry(ctx, sessionKey, model, systemPrompt, bc)
		if err != nil {
			return nil, err
		}
		// Tear down both the session AND its per-session bridge listener.
		defer func() { _ = closeEntry(entry) }()
		resp, err := p.turnOnEntry(ctx, entry, userMsg, bc)
		// No session means a call that only produces text (summary, title,
		// memory), so asking again is harmless. A subagent has effects.
		if sideEffects, _ := req.Options[OptSideEffects].(bool); errors.Is(err, ErrAgyNoAnswer) && !sideEffects {
			err = fmt.Errorf("%w%w", errResendable{}, err)
		}
		return resp, err
	}

	// Sessions are created lazily on first Chat: the systemPrompt captured here is
	// the one that reaches GEMINI.md at creation. Subsequent turns reuse the live
	// session (GEMINI.md already written) and only send the user message.
	// A new process for a conversation that has turns behind it (restart, idle
	// reap) knows none of them.
	p.mu.Lock()
	_, live := p.sessions[sessionKey]
	p.mu.Unlock()
	if !live && slices.ContainsFunc(req.Messages, func(m Message) bool { return m.Role == "assistant" }) {
		p.restarted.Store(sessionKey, true)
	}

	resent := false
	for {
		entry, err := p.getOrCreateEntry(ctx, sessionKey, model, systemPrompt, bc)
		if err != nil {
			return nil, err
		}
		resp, err := p.turnOnEntry(ctx, entry, userMsg, bc)
		// A timed-out agy may still be working and would draw its late answer
		// under the next prompt: the next turn starts a new process.
		spent := entry.isSpent()
		if spent {
			p.drop(sessionKey, entry)
			p.restarted.Store(sessionKey, true)
		}
		// Once: a new session that takes no message either is an error.
		if errors.Is(err, agycli.ErrNotSent) && !resent {
			resent = true
			continue
		}
		if errors.Is(err, errAgySessionSpent) {
			p.drop(sessionKey, entry)
			continue
		}
		// Told only to a person who is reading; otherwise it waits for one.
		// Not on the answer of the process being dropped: on the next one's.
		if userTurn, _ := req.Options[OptUserTurn].(bool); err == nil && userTurn && !spent {
			if _, lost := p.restarted.LoadAndDelete(sessionKey); lost {
				resp.Content = agyRestartedNotice + "\n\n" + resp.Content
			}
		}
		return resp, err
	}
}

const agyRestartedNotice = "（前面的對話已重新開始，我不記得先前的內容。）"

var errAgySessionSpent = errors.New("agy-cli: session is spent")

func (e *sessionEntry) isSpent() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.spent
}

// drop closes entry and removes it if it is still the one kept for key.
func (p *AgyCLIProvider) drop(key string, entry *sessionEntry) {
	p.mu.Lock()
	if p.sessions[key] != entry {
		p.mu.Unlock()
		return
	}
	delete(p.sessions, key)
	p.mu.Unlock()
	_ = closeEntry(entry)
}

// turnOnEntry serializes the turn on the session, sends ONLY the user message,
// and maps the TurnResult to a ChatResponse. The system prompt is never folded
// into the prompt — it was written to the session's GEMINI.md at creation so agy
// reads it as system/context instructions (see the file header).
func (p *AgyCLIProvider) turnOnEntry(ctx context.Context, entry *sessionEntry, userMsg string, bc BridgeContext) (*ChatResponse, error) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.scope != scopeOf(bc) {
		entry.spent = true
	}
	if entry.turn != nil && !entry.spent {
		// Nobody is asking until agy takes the new message: what it does
		// before that is left over from the turn before.
		turn := entry.turn
		turn.Clear()
		ctx = agycli.WithBeforeSend(ctx, func() { turn.Set(bc) })
		defer turn.Clear()
	}
	if entry.spent {
		return nil, errAgySessionSpent
	}

	turn, err := entry.sess.SendPrompt(ctx, userMsg)
	// Whatever broke it, the session is not kept for the next message.
	// Nor is one that may still act, or gave no answer: it would do so in the
	// next person's turn.
	entry.spent = turn.TimedOut || turn.Unfinished || err != nil || strings.TrimSpace(turn.Answer) == ""
	if err != nil {
		if errors.Is(err, agycli.ErrNotSent) || ctx.Err() != nil {
			return nil, fmt.Errorf("agy-cli: send prompt: %w", err)
		}
		slog.Warn("agy-cli: prompt may not have been sent", "name", p.name, "error", err)
		return nil, ErrAgyNoAnswer
	}

	// Refresh idle bookkeeping.
	entry.lastUsed = time.Now()

	if turn.Confidence == agycli.ConfidenceLow {
		slog.Debug("agy-cli: low-confidence answer extraction", "name", p.name)
	}

	finishReason := "stop"
	if turn.TimedOut {
		finishReason = "error"
	}
	// A cancelled caller must not look like a finished turn.
	if err := ctx.Err(); err != nil {
		// agy may still be working on it, and would call tools in the next
		// person's turn.
		entry.spent = true
		return nil, err
	}
	// An error, not stand-in text: callers that store answers (summaries,
	// memory, titles) must not store a notice.
	if turn.Blocked {
		slog.Warn("agy-cli: turn ended, agy kept asking for permission", "name", p.name)
		return nil, ErrAgyBlocked
	}
	if strings.TrimSpace(turn.Answer) == "" {
		slog.Warn("agy-cli: no answer found for the turn", "name", p.name, "timed_out", turn.TimedOut)
		return nil, ErrAgyNoAnswer
	}
	return &ChatResponse{
		Content:      turn.Answer,
		FinishReason: finishReason,
		HiddenPaths:  turn.HiddenPaths,
	}, nil
}

// ErrAgyNoAnswer reports that a turn's answer could not be obtained. agy may
// have done the work already, so a turn that can have effects is never sent
// again, by retry or by another model. Chat surfaces show AgyNotice.
var ErrAgyNoAnswer error = agyNoAnswer{}

// AgyNoAnswerNotice is what the user is told when nothing more is known.
const AgyNoAnswerNotice = "（這次沒有取得回覆內容，請再問一次。）"

// ErrAgyBlocked is an ErrAgyNoAnswer whose turn was ended because agy kept
// asking for permissions nobody can give on a chat channel.
var ErrAgyBlocked error = agyBlocked{}

// AgyBlockedNotice is what the user is told then.
const AgyBlockedNotice = "（這次沒有完成：助理想用的方式需要有人授權，這裡無法授權。請換個說法再試一次；要找檔案的話，請附上完整檔名。）"

type agyBlocked struct{ agyNoAnswer }

func (agyBlocked) Error() string { return "agy-cli: turn ended, agy kept asking for permission" }

func (agyBlocked) Is(target error) bool { return target == ErrAgyNoAnswer }

// AgyNotice returns what to tell the user about an ErrAgyNoAnswer.
func AgyNotice(err error) string {
	if errors.Is(err, ErrAgyBlocked) {
		return AgyBlockedNotice
	}
	return AgyNoAnswerNotice
}

// IsAgyNoReply reports whether a chat should show AgyNotice for err:
// there is no answer, or no agy took the message. In the second case nothing was
// done, so err may still be retried.
func IsAgyNoReply(err error) bool {
	return errors.Is(err, ErrAgyNoAnswer) || errors.Is(err, agycli.ErrNotSent)
}

// OptSideEffects marks a request without a session whose turn can still act,
// such as a subagent's.
const OptSideEffects = "side_effects"

// OptCallerIdentity holds, for a request without a session that may still use
// tools, the identity options (OptAgentID, OptUserID, ...) it acts for. They are
// not set at the top level, where providers would change what they do.
const OptCallerIdentity = "caller_identity"

type agyNoAnswer struct{}

func (agyNoAnswer) Error() string {
	return "agy-cli: no answer could be obtained for this turn"
}

// NoResend tells packages this one imports (cron) not to run the turn again.
func (agyNoAnswer) NoResend() bool { return true }

// errResendable marks a failure of a call with no effects.
type errResendable struct{}

func (errResendable) Error() string { return "" }

// getOrCreateEntry returns the live session for sessionKey, creating it under the
// provider lock if absent. Concurrent turns on the same key then serialize on the
// entry's own mutex (mirrors claude-cli's per-session locking). systemPrompt is
// used ONLY when the session is created here (written to GEMINI.md); once a
// session exists it is reused unchanged and systemPrompt is ignored.
func (p *AgyCLIProvider) getOrCreateEntry(ctx context.Context, sessionKey, model, systemPrompt string, bc BridgeContext) (*sessionEntry, error) {
	p.mu.Lock()
	if entry, ok := p.sessions[sessionKey]; ok {
		p.mu.Unlock()
		return entry, nil
	}
	p.mu.Unlock()

	// Create outside the provider lock (NewSession can block on tmux/ready), then
	// re-check under the lock so a racing creator wins-once.
	entry, err := p.createEntry(ctx, sessionKey, model, systemPrompt, bc)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if existing, ok := p.sessions[sessionKey]; ok {
		p.mu.Unlock()
		// Lost the race: discard the one we just built (incl. its bridge listener).
		_ = closeEntry(entry)
		return existing, nil
	}
	if p.isClosed() {
		// Provider shut down while we were creating; don't leak the session
		// (or its bridge listener).
		p.mu.Unlock()
		_ = closeEntry(entry)
		return nil, fmt.Errorf("agy-cli: provider is closed")
	}
	p.sessions[sessionKey] = entry
	p.mu.Unlock()
	return entry, nil
}

// createEntry builds a fresh live session for sessionKey (no map registration).
// systemPrompt is passed to SessionOptions.SystemPrompt so NewSession writes it to
// <workDir>/GEMINI.md before launch (agy reads it as system/context instructions).
//
// When a bridge is wired, the goclaw MCP bridge is provisioned for this session
// BEFORE the agy process is launched, in this strict order:
//  1. Start a per-session 127.0.0.1 loopback listener bound to bc's identity
//     (variant 2: the port IS the credential).
//  2. Write the static-shape bridge entry (that listener's URL + shared
//     bearer) into agy's global MCP config. This MUST precede launch because agy
//     reads the config and connects to the bridge during startup.
//  3. Launch agy (NewSession).
//
// CONCURRENCY (probe 2026-06-22, MEASURED): the config file is SHARED, but agy
// reads it ONLY at startup and does NOT re-read mid-session, so a concurrent
// session overwriting the file after THIS agy has launched does not affect it.
// Step 2 must still precede launch so the fresh agy snapshots THIS session's URL.
// Sessions with a bridge are launched one at a time, and each is allowed only the
// server with its own name, so an agy that does find another session's URL cannot
// use it. Those without one neither wait nor write the file: they are allowed no
// server at all. See BridgeSessionListeners.Start and
// docs/agy-bridge-design.md.
//
// If anything fails after the listener is started, the listener is torn down so
// no loopback port leaks.
func (p *AgyCLIProvider) createEntry(ctx context.Context, sessionKey, model, systemPrompt string, bc BridgeContext) (_ *sessionEntry, err error) {
	// Snapshot bridge deps under the lock (SetBridge may run concurrently).
	p.mu.Lock()
	bridge := p.bridge
	gatewayToken := p.gatewayToken
	denied := slices.Clone(p.bridgeDenied)
	writeCfg := p.writeBridgeConfig
	p.mu.Unlock()

	workDir, release, err := p.takeWorkDir(bc.TenantID, sessionKey)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			release()
		}
	}()

	// The bridge acts for an agent and the person it talks to. A call that names
	// no agent (summary, title, classification) gets none: there would
	// be nobody whose rights its tools could be checked against.
	agentID, _ := uuid.Parse(bc.AgentID)
	withBridge := bridge != nil && agentID != uuid.Nil

	if withBridge && writeCfg != nil {
		// One launch at a time: every agy reads the same file when it starts, and
		// must not find the bridge of another person there.
		done, err := p.waitToLaunch(ctx, sessionKey == "")
		if err != nil {
			return nil, err
		}
		defer done()
	}

	var bridgeCloser func() error
	var turn *BridgeTurn
	bridgeServer := ""
	if withBridge {
		// 1. Bind a per-session loopback listener to this session's identity.
		started := bc
		if sessionKey != "" {
			// agy lists its tools while starting, as the one it starts for.
			turn = &BridgeTurn{}
			turn.Set(bc)
			started.Turn = turn
		}
		bridgeURL, closer, err := bridge.StartForBridgeContext(started, sessionKey)
		if err != nil {
			return nil, fmt.Errorf("agy-cli: start bridge listener: %w", err)
		}
		bridgeCloser = closer
		seed := bc.TenantID + "\x00" + sessionKey
		if sessionKey == "" { // several may run at once
			seed = bridgeURL
		}
		bridgeServer = agycli.BridgeServerName(seed)

		// 2. Write the bridge entry into agy's global config BEFORE launch so the
		// freshly-spawned agy loads THIS session's bridge URL.
		if writeCfg != nil {
			servers := agycli.BuildAgyBridgeServers(bridgeServer, bridgeURL, gatewayToken)
			if _, werr := writeCfg(servers); werr != nil {
				// Could not publish the bridge entry — reclaim the port and fail
				// rather than launch an agy that can't reach the bridge.
				_ = bridgeCloser()
				return nil, fmt.Errorf("agy-cli: write bridge config: %w", werr)
			}
		}
	}

	// 3. Launch agy.
	sess, err := p.newSession(ctx, agycli.SessionOptions{
		Workdir:         workDir,
		Model:           model,
		SystemPrompt:    systemPrompt,
		SkipPermissions: p.skipPermissions,
		Sandbox:         p.sandbox,
		BridgeServer:    bridgeServer,
		BridgeDenied:    denied,
		// Their work directories are used again: the transcript would be ambiguous.
		ScreenOnly: sessionKey == "",
	})
	if err != nil {
		if bridgeCloser != nil {
			_ = bridgeCloser()
		}
		return nil, fmt.Errorf("agy-cli: new session: %w", err)
	}
	return &sessionEntry{sess: sess, lastUsed: time.Now(), bridgeCloser: bridgeCloser, release: release,
		turn: turn, scope: scopeOf(bc)}, nil
}

// waitToLaunch returns when it is this call's turn to start an agy, and what to
// call afterwards. Nothing has been sent when it gives up.
func (p *AgyCLIProvider) waitToLaunch(ctx context.Context, subagent bool) (done func(), err error) {
	waiting, cancel := context.WithTimeout(ctx, launchWait)
	defer cancel()
	var held []chan struct{}
	done = func() {
		for _, line := range held {
			<-line
		}
	}
	lines := []chan struct{}{p.launching}
	if subagent {
		lines = []chan struct{}{p.subagentLaunch, p.launching}
	}
	for _, line := range lines {
		select {
		case line <- struct{}{}:
			held = append(held, line)
		case <-waiting.Done():
			done()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			slog.Warn("agy-cli: gave up waiting for other launches", "name", p.name, "waited", launchWait)
			return nil, fmt.Errorf("agy-cli: other launches take too long: %w: %w", agycli.ErrNotSent, waiting.Err())
		}
	}
	return done, nil
}

// takeWorkDir returns the directory for a session and what to call when it is no
// longer used. Calls without a key may run at once and each has rules and
// instructions of its own there, so each takes one nobody is using. They are
// taken again later rather than made anew: agy keeps a list of all it has seen.
func (p *AgyCLIProvider) takeWorkDir(tenantID, sessionKey string) (dir string, release func(), err error) {
	if sessionKey != "" {
		dir, err = p.ensureWorkDir(tenantID, sessionKey)
		return dir, func() {}, err
	}
	for n := 0; ; n++ {
		key := ""
		if n > 0 {
			key = fmt.Sprintf("\x00%d", n)
		}
		if dir, err = p.ensureWorkDir(tenantID, key); err != nil {
			return "", nil, err
		}
		if _, used := p.keyless.LoadOrStore(dir, true); !used {
			return dir, sync.OnceFunc(func() { p.keyless.Delete(dir) }), nil
		}
	}
}

// ensureWorkDir returns a stable per-session workdir under baseWorkDir and creates
// it. The transcript is attributed by directory, so two keys must never share
// one: the name carries a hash of tenant and key, and there is no fallback to a
// shared directory. Empty session keys get a "default" name.
func (p *AgyCLIProvider) ensureWorkDir(tenantID, sessionKey string) (string, error) {
	prefix := sanitizePathSegment(sessionKey)
	for len(prefix) > 80 {
		_, size := utf8.DecodeLastRuneInString(prefix)
		prefix = prefix[:len(prefix)-size]
	}
	sum := sha256.Sum256([]byte(tenantID + "\x00" + sessionKey))
	// Absolute: agy records the directory it runs in, and the answer is found by
	// that record.
	dir, err := filepath.Abs(filepath.Join(p.baseWorkDir, fmt.Sprintf("%s-%x", prefix, sum[:8])))
	if err != nil {
		return "", errors.New("agy-cli: cannot resolve the session work directory")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.Warn("agy-cli: failed to create workdir", "error", err)
		return "", errors.New("agy-cli: cannot create the session work directory")
	}
	return dir, nil
}

// Close closes all live sessions and stops the idle reaper. Implements io.Closer
// and is idempotent.
func (p *AgyCLIProvider) Close() error {
	p.closeOnce.Do(func() {
		close(p.closed)
		p.mu.Lock()
		entries := p.sessions
		p.sessions = make(map[string]*sessionEntry)
		p.mu.Unlock()
		for key, entry := range entries {
			if err := closeEntry(entry); err != nil {
				slog.Warn("agy-cli: failed to close session", "session_key", key, "error", err)
			}
		}
	})
	return nil
}

// isClosed reports whether Close() has been called.
func (p *AgyCLIProvider) isClosed() bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}

// reapLoop periodically evicts idle sessions until the provider is closed.
func (p *AgyCLIProvider) reapLoop() {
	ticker := time.NewTicker(agyCLIReapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.closed:
			return
		case <-ticker.C:
			p.reapIdle(time.Now())
		}
	}
}

// reapIdle closes and removes every session unused for longer than idleTTL. It is
// exported-to-package (lowercase) so tests can drive eviction deterministically
// without waiting on the ticker.
func (p *AgyCLIProvider) reapIdle(now time.Time) {
	p.mu.Lock()
	var toClose []*sessionEntry
	for key, entry := range p.sessions {
		if now.Sub(entry.lastUsed) > p.idleTTL {
			toClose = append(toClose, entry)
			delete(p.sessions, key)
		}
	}
	p.mu.Unlock()

	for _, entry := range toClose {
		if err := closeEntry(entry); err != nil {
			slog.Warn("agy-cli: failed to close idle session", "error", err)
		}
	}
}
