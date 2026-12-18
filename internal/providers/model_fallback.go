package providers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
)

// stickyDegrade remembers "tenant|agent|YYYY-MM" (UTC) keys whose primary was refused
// by the usage cap. For the rest of that month the primary is skipped and turns
// go straight to the cap-exempt candidate, so API and CLI answers do not
// interleave. In memory only: a restart clears it, and replicas stick
// independently (controller ruling 2026-12-11, no TTL).
var stickyDegrade sync.Map

// now0 is the provider's clock (test seam p.now, else time.Now).
func (p *ModelFallbackProvider) now0() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *ModelFallbackProvider) stickyKey() string {
	if p.agentKey == "" {
		return ""
	}
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	return p.tenantID + "|" + p.agentKey + "|" + now().UTC().Format("2006-01")
}

func (p *ModelFallbackProvider) hasCapExemptFallback() bool {
	for _, f := range p.fallbacks {
		if f.Provider != nil && bypassesUsageCaps(f.Provider) {
			return true
		}
	}
	return false
}

// markSticky starts the monthly sticky degrade, only when something cap-exempt
// can actually serve (otherwise skipping the primary would just fail requests
// the primary could still answer).
func (p *ModelFallbackProvider) markSticky() {
	k := p.stickyKey()
	if k == "" || !p.hasCapExemptFallback() {
		return
	}
	if _, loaded := stickyDegrade.LoadOrStore(k, struct{}{}); !loaded {
		slog.Info("model_fallback.budget_sticky", "tenant", p.tenantID, "agent", p.agentKey, "month", k[strings.LastIndex(k, "|")+1:])
	}
}

// FallbackCandidate is one runtime provider/model fallback option.
type FallbackCandidate struct {
	ProviderName string
	Model        string
	Provider     Provider
}

// ModelFallbackProvider wraps a primary provider with ordered fallback
// provider/model candidates. The primary candidate is always tried first.
type ModelFallbackProvider struct {
	primary     FallbackCandidate
	fallbacks   []FallbackCandidate
	classifier  ErrorClassifier
	tracker     *CooldownTracker
	maxAttempts int

	// isBudgetRefusal, when set, marks errors that are a usage-cap refusal
	// (cap exhausted, pricing unknown). They are produced by the pre-call
	// reservation hook, not by the provider, so they say nothing about the
	// primary's health: runOrdered moves on to the next candidate without a
	// cooldown. Injected (not imported) because the caps package imports this
	// one. agentKey only labels the Warn log.
	isBudgetRefusal func(error) bool
	agentKey        string
	tenantID        string
	now             func() time.Time // test seam; nil = time.Now
}

// MidTurnBudgetError: the usage cap refused a request in the middle of a turn
// (tool rounds already executed). The turn ends; the next turn degrades from
// its start. Unwraps to the cap error.
type MidTurnBudgetError struct {
	Err error
	// CanDegrade: a cap-exempt candidate exists, so the next turn can be
	// served. When false a resend would be refused again.
	CanDegrade bool
}

func (e *MidTurnBudgetError) Error() string {
	return "usage cap reached mid-turn after tool execution: " + e.Err.Error()
}
func (e *MidTurnBudgetError) Unwrap() error { return e.Err }

// OptToolsExecutedThisTurn is set by the agent loop when tools have already run
// in the current run (turn). The loop itself appends role=user messages inside
// a turn (tool-loop and read-only warnings, user follow-ups, the last-iteration
// nudge), so the message tail alone cannot tell a turn start from mid-turn.
const OptToolsExecutedThisTurn = "tools_executed_this_turn"

// toolsRanThisTurn: the loop's explicit flag, or (for callers that do not set
// it) a tool round after the last user message.
func toolsRanThisTurn(req ChatRequest) bool {
	if v, _ := req.Options[OptToolsExecutedThisTurn].(bool); v {
		return true
	}
	return hasToolRoundInCurrentTurn(req.Messages)
}

// hasToolRoundInCurrentTurn reports whether messages after the last user
// message contain an assistant tool call or a tool result.
func hasToolRoundInCurrentTurn(msgs []Message) bool {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == "user" {
			return false
		}
		if m.Role == "tool" || len(m.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

// capSessionResetter is implemented by cap-exempt candidates that keep their own
// conversation (claude-cli --resume).
type capSessionResetter interface {
	ResetCapFallbackSession(sessionKey, suffix string) error
}

// resetCapFallbackSessions drops this month's capfb session of every candidate
// that keeps one, after a mid-turn stop: a warm session would resume without
// the turn the API side just ran, so the next degraded turn must start cold
// and replay the loop history. A failure only logs a Warn.
func (p *ModelFallbackProvider) resetCapFallbackSessions(req ChatRequest) {
	key, _ := req.Options[OptSessionKey].(string)
	p.ResetCapFallbackSessionsFor(key)
}

// ResetCapFallbackSessionsFor is resetCapFallbackSessions for a session key. The
// pipeline calls it once more after the interrupted turn has been saved: a run
// of the same session that started between the first reset and the save would
// otherwise leave a warm CLI session that does not contain that turn.
func (p *ModelFallbackProvider) ResetCapFallbackSessionsFor(key string) {
	if key == "" {
		return
	}
	suffix := p.capFallbackSuffix()
	for _, f := range p.fallbacks {
		r, ok := f.Provider.(capSessionResetter)
		if !ok {
			continue
		}
		if err := r.ResetCapFallbackSession(key, suffix); err != nil {
			slog.Warn("model_fallback.capfb_session_reset_failed", "tenant", p.tenantID, "agent", p.agentKey,
				"provider", f.ProviderName, "suffix", suffix, "error", err.Error())
		}
	}
}

// usageCapExempt is implemented by providers that the usage-cap service never
// enforces (claude-cli), so a cap refusal of an earlier candidate may fall
// through to them.
type usageCapExempt interface{ BypassesUsageCaps() bool }

func bypassesUsageCaps(p Provider) bool {
	u, ok := p.(usageCapExempt)
	return ok && u.BypassesUsageCaps()
}

// capFallbackMarker joins a session key and its cap-fallback month; reset code
// (ResetCLISession) enumerates sessions by it.
const capFallbackMarker = ":capfb-"

var capFallbackMonthRe = regexp.MustCompile(`^\d{4}-\d{2}$`)

// capFallbackSuffix names the claude-cli session used after a cap refusal
// (appended to the session key by the CLI provider only; see OptCLISessionSuffix).
// Its first turn is cold, so the loop's history is replayed as a preamble;
// later turns resume it. UTC month, matching the monthly usage-cap window.
func (p *ModelFallbackProvider) capFallbackSuffix() string {
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	return capFallbackMarker + now().UTC().Format("2006-01")
}

// SetBudgetRefusal lets a cap refusal reach the next fallback candidate.
// match reports whether err is a usage-cap refusal; agentKey labels the log.
// tenantID scopes the monthly sticky degrade (an agent key is unique only
// inside a tenant).
func (p *ModelFallbackProvider) SetBudgetRefusal(tenantID, agentKey string, match func(error) bool) {
	p.tenantID = tenantID
	p.agentKey = agentKey
	p.isBudgetRefusal = match
}

type FallbackCallInfo struct {
	Streamed bool
}

type FallbackAfterCall func(*ChatResponse, error, FallbackCallInfo)
type FallbackBeforeCall func(ctx context.Context, entry FallbackCandidate, req ChatRequest) (after FallbackAfterCall, err error)

func NewModelFallbackProvider(primary FallbackCandidate, fallbacks []FallbackCandidate, maxAttempts int, cooldownEnabled bool) *ModelFallbackProvider {
	var tracker *CooldownTracker
	if cooldownEnabled {
		tracker = NewCooldownTracker(0)
	}
	return &ModelFallbackProvider{
		primary:     primary,
		fallbacks:   fallbacks,
		classifier:  NewDefaultClassifier(),
		tracker:     tracker,
		maxAttempts: maxAttempts,
	}
}

func (p *ModelFallbackProvider) PrimaryProvider() Provider {
	return p.primary.Provider
}

func (p *ModelFallbackProvider) Name() string {
	if p.primary.Provider != nil {
		return p.primary.Provider.Name()
	}
	return p.primary.ProviderName
}

func (p *ModelFallbackProvider) DefaultModel() string {
	if p.primary.Model != "" {
		return p.primary.Model
	}
	if p.primary.Provider != nil {
		return p.primary.Provider.DefaultModel()
	}
	return ""
}

func (p *ModelFallbackProvider) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	return p.runOrdered(ctx, req, func(ctx context.Context, entry FallbackCandidate, req ChatRequest) (*ChatResponse, error) {
		nextReq := req
		nextReq.Model = entry.Model
		return entry.Provider.Chat(ctx, nextReq)
	})
}

func (p *ModelFallbackProvider) ChatWithHook(ctx context.Context, req ChatRequest, before FallbackBeforeCall) (*ChatResponse, error) {
	return p.runOrdered(ctx, req, func(ctx context.Context, entry FallbackCandidate, req ChatRequest) (*ChatResponse, error) {
		nextReq := req
		nextReq.Model = entry.Model
		after, err := before(ctx, entry, nextReq)
		if err != nil {
			return nil, err
		}
		resp, err := entry.Provider.Chat(ctx, nextReq)
		if after != nil {
			after(resp, err, FallbackCallInfo{})
		}
		return resp, err
	})
}

func (p *ModelFallbackProvider) ChatStream(ctx context.Context, req ChatRequest, onChunk func(StreamChunk)) (*ChatResponse, error) {
	return p.runOrdered(ctx, req, func(ctx context.Context, entry FallbackCandidate, req ChatRequest) (*ChatResponse, error) {
		nextReq := req
		nextReq.Model = entry.Model
		streamed := false
		resp, err := entry.Provider.ChatStream(ctx, nextReq, func(chunk StreamChunk) {
			if chunk.Content != "" || chunk.Thinking != "" || len(chunk.Images) > 0 {
				streamed = true
			}
			onChunk(chunk)
		})
		if streamed && err != nil {
			return nil, noFallbackAfterStreamError{err: err}
		}
		return resp, err
	})
}

func (p *ModelFallbackProvider) ChatStreamWithHook(ctx context.Context, req ChatRequest, onChunk func(StreamChunk), before FallbackBeforeCall) (*ChatResponse, error) {
	return p.runOrdered(ctx, req, func(ctx context.Context, entry FallbackCandidate, req ChatRequest) (*ChatResponse, error) {
		nextReq := req
		nextReq.Model = entry.Model
		after, err := before(ctx, entry, nextReq)
		if err != nil {
			return nil, err
		}
		streamed := false
		resp, err := entry.Provider.ChatStream(ctx, nextReq, func(chunk StreamChunk) {
			if chunk.Content != "" || chunk.Thinking != "" || len(chunk.Images) > 0 {
				streamed = true
			}
			onChunk(chunk)
		})
		if after != nil {
			after(resp, err, FallbackCallInfo{Streamed: streamed})
		}
		if streamed && err != nil {
			return nil, noFallbackAfterStreamError{err: err}
		}
		return resp, err
	})
}

func (p *ModelFallbackProvider) runOrdered(
	ctx context.Context,
	req ChatRequest,
	call func(context.Context, FallbackCandidate, ChatRequest) (*ChatResponse, error),
) (*ChatResponse, error) {
	candidates := p.orderedCandidates(req.Model)
	var attempts []FailoverAttempt
	budgetRefused := false // an earlier candidate was refused by the usage cap
	skipPrimary := false   // sticky degrade: the primary was refused earlier this month
	if sk := p.stickyKey(); sk != "" && p.isBudgetRefusal != nil && !toolsRanThisTurn(req) {
		if _, ok := stickyDegrade.Load(sk); ok {
			skipPrimary, budgetRefused = true, true
		}
	}
	budgetSkips := 0 // candidates skipped for the cap; they do not use up max_attempts
	for i, entry := range candidates {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if p.maxAttempts > 0 && i-budgetSkips >= p.maxAttempts {
			break
		}
		if skipPrimary && i == 0 {
			budgetSkips++
			slog.Debug("model_fallback.sticky_skip_primary", "tenant", p.tenantID, "agent", p.agentKey,
				"provider", entry.ProviderName, "model", entry.Model)
			continue
		}
		key := CooldownKey(entry.ProviderName, entry.Model)
		if p.tracker != nil && !p.tracker.IsAvailable(key) && !p.tracker.ShouldProbe(key) {
			continue
		}
		if budgetRefused && !bypassesUsageCaps(entry.Provider) {
			budgetSkips++
			// The usage cap refused an earlier candidate; another capped source
			// would only move the spend. Only cap-exempt candidates (claude-cli)
			// may serve the request.
			slog.Warn("model_fallback.skip_capped_candidate", "tenant", p.tenantID, "agent", p.agentKey,
				"provider", entry.ProviderName, "model", entry.Model,
				"reason", "usage_cap_refused_earlier_candidate")
			attempts = append(attempts, FailoverAttempt{
				Candidate:      ModelCandidate{Provider: entry.ProviderName, Model: entry.Model, ProfileID: entry.ProviderName + "/" + entry.Model},
				Classification: FailoverClassification{Kind: "skipped_capped"},
				Err:            fmt.Errorf("skipped: %s is subject to usage caps", entry.ProviderName),
			})
			continue
		}
		callReq := req
		if budgetRefused && bypassesUsageCaps(entry.Provider) {
			if sk, _ := req.Options[OptSessionKey].(string); sk != "" {
				opts := make(map[string]any, len(req.Options))
				for k, v := range req.Options {
					opts[k] = v
				}
				opts[OptCLISessionSuffix] = p.capFallbackSuffix()
				callReq.Options = opts
			}
		}
		resp, err := call(ctx, entry, callReq)
		if err == nil {
			if p.tracker != nil {
				p.tracker.RecordSuccess(key)
			}
			return resp, nil
		}
		if streamErr, ok := err.(noFallbackAfterStreamError); ok {
			return nil, streamErr.err
		}
		if p.isBudgetRefusal != nil && p.isBudgetRefusal(err) {
			// Not classified (the shared classifier stays untouched: billing
			// would raise bgalert and a cooldown) and never recorded as a
			// failure of the primary, so the next request tries it again.
			slog.Warn("model_fallback.budget_refusal", "tenant", p.tenantID, "agent", p.agentKey,
				"provider", entry.ProviderName, "model", entry.Model,
				"reason", "usage_cap", "error", err.Error())
			attempts = append(attempts, FailoverAttempt{
				Candidate:      ModelCandidate{Provider: entry.ProviderName, Model: entry.Model, ProfileID: entry.ProviderName + "/" + entry.Model},
				Classification: FailoverClassification{Kind: "budget_refusal"},
				Err:            err,
			})
			p.markSticky()
			if toolsRanThisTurn(req) {
				// Tools already ran this turn. A cap-exempt candidate (claude-cli
				// --resume sees only the last user message) could run the same
				// write tools again, so end the turn instead of switching source.
				p.resetCapFallbackSessions(req)
				return nil, &MidTurnBudgetError{Err: err, CanDegrade: p.hasCapExemptFallback()}
			}
			budgetRefused = true
			continue
		}
		if budgetRefused && bypassesUsageCaps(entry.Provider) {
			// The usage cap is exhausted and the cap-exempt candidate that was
			// meant to cover it failed too: make that combination visible.
			slog.Warn("model_fallback.cap_exempt_candidate_failed", "tenant", p.tenantID, "agent", p.agentKey,
				"month", p.now0().UTC().Format("2006-01"), "provider", entry.ProviderName, "model", entry.Model,
				"sticky", skipPrimary, "error", err.Error())
		}
		if errors.Is(err, ErrCLIMessageTooLarge) {
			// The user's message is the problem, not the candidate: no cooldown
			// (it would skip this candidate for every other conversation of the
			// agent) and no further candidate can take a message this size.
			return nil, err
		}
		if errors.Is(err, ErrAgyNoAnswer) {
			// Says nothing about the candidate's health, so no cooldown. Only a
			// call with no effects may go on to another candidate.
			if errors.As(err, new(errResendable)) {
				attempts = append(attempts, FailoverAttempt{
					Candidate: ModelCandidate{Provider: entry.ProviderName, Model: entry.Model, ProfileID: entry.ProviderName + "/" + entry.Model},
					Err:       err,
				})
				continue
			}
			return nil, err
		}
		classification := ClassifyHTTPError(p.classifier, err)
		attempts = append(attempts, FailoverAttempt{
			Candidate:      ModelCandidate{Provider: entry.ProviderName, Model: entry.Model, ProfileID: entry.ProviderName + "/" + entry.Model},
			Classification: classification,
			Err:            err,
		})
		if p.tracker != nil && classification.Kind == "reason" {
			p.tracker.RecordFailure(key, classification.Reason)
		}
		if classification.Kind == "context_overflow" || classification.Reason == FailoverUnknown {
			return nil, err
		}
	}
	return nil, &FailoverSummaryError{Attempts: attempts}
}

func (p *ModelFallbackProvider) orderedCandidates(requestModel string) []FallbackCandidate {
	primary := p.primary
	if requestModel != "" {
		primary.Model = requestModel
	}
	out := []FallbackCandidate{primary}
	for _, fallback := range p.fallbacks {
		if fallback.Provider == nil || fallback.ProviderName == "" || fallback.Model == "" {
			continue
		}
		if fallback.ProviderName == primary.ProviderName && fallback.Model == primary.Model {
			continue
		}
		out = append(out, fallback)
	}
	return out
}

type noFallbackAfterStreamError struct {
	err error
}

func (e noFallbackAfterStreamError) Error() string {
	return e.err.Error()
}
