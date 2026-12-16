package cmd

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/adhocore/gronx"
	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/sessions"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// curationChannelName is the only channel whose pending group discussion is
// curated into the vault. LINE WORKS is the sole supported platform for this
// feature by design.
const curationChannelName = "lineworks"

// curationPollInterval is how often the sweep wakes to check whether the
// configured cron cadence has elapsed. A coarse poll (1 minute) is enough for an
// hourly business-hours cadence and keeps idle-time CPU negligible.
const curationPollInterval = time.Minute

// curationRunTimeout bounds a single per-group curation turn so a hung agent
// cannot block the sweep (mirrors the cron job timeout discipline).
const curationRunTimeout = 5 * time.Minute

// curationFallbackKeepRecent is the defensive trim floor when config resolves a
// non-positive keep-recent (EffectiveKeepRecent already defaults to 40).
const curationFallbackKeepRecent = 40

// curationVaultMaxLines / curationVaultMaxBytes bound how much of the existing
// LONGTERM.md is fed back into the curator prompt for merge-delta. Generous, but
// capped so a large index does not blow the prompt budget.
const (
	curationVaultMaxLines = 400
	curationVaultMaxBytes = 24000
)

// --- Stage 2 dependency seams (interfaces so curate is unit-testable) ---

// curationScheduler is the subset of *scheduler.Scheduler curate needs.
type curationScheduler interface {
	Schedule(ctx context.Context, lane string, req agent.RunRequest) <-chan scheduler.RunOutcome
}

// curationAgentResolver resolves the agent (key + tenant) used to scope the
// curation session and the curator provider. GetByKey serves the configured
// curating agent; without one, GetByID maps a channel instance's agent_id to
// the agent that serves it (its memory backend decides where write_file lands),
// and GetDefault is the last resort.
type curationAgentResolver interface {
	GetDefault(ctx context.Context) (*store.AgentData, error)
	GetByID(ctx context.Context, id uuid.UUID) (*store.AgentData, error)
	GetByKey(ctx context.Context, agentKey string) (*store.AgentData, error)
}

// curationChannelResolver lists channel instances so curation can find the
// agent that serves a given channel type (the pending rows carry the channel
// TYPE, e.g. "lineworks"). Required so curation runs as the channel's own agent
// rather than the global default — otherwise the curator's memory backend is
// wrong and the vault is never written.
type curationChannelResolver interface {
	ListEnabled(ctx context.Context) ([]store.ChannelInstanceData, error)
}

// curationSessionResetter resets + persists the curation session before each run
// so a previous run's context does not leak into the next.
type curationSessionResetter interface {
	Reset(ctx context.Context, key string)
	Save(ctx context.Context, key string) error
}

// curationLoop is what curation asks the curating agent's loop before it pays
// for a turn. *agent.Loop implements it.
type curationLoop interface {
	OffersTool(req *agent.RunRequest, name string) bool
	WritesVaultMemory() bool
	MessageByteLimit() int
}

// curationLoopResolver returns the loop the curation turn would run on.
type curationLoopResolver func(ctx context.Context, agentKey string) (curationLoop, error)

var _ curationLoop = (*agent.Loop)(nil)

// curationProviderResolver resolves a curator provider override by name.
type curationProviderResolver interface {
	GetForTenant(tenantID uuid.UUID, name string) (providers.Provider, error)
}

// curationSweeper periodically curates accumulated UNMENTIONED LINE WORKS group
// discussion into each group's vault LONGTERM.md, via an agent turn.
//
// Sweep-vs-cron-service rationale: the cron Service (internal/cron) is a
// user-facing job store (jobs are persisted JSON rows created via AddJob and
// fired by a single shared onJob handler). It has no clean way to register a
// system-owned, non-persisted handler bound to a config-driven cron expr. The
// heartbeat ticker is the established precedent for a system-owned periodic
// sweep, so this mirrors that shape: a standalone goroutine ticker that
// re-evaluates the configured cron cadence (reusing the project's gronx engine)
// on each poll. This keeps the feature additive and avoids polluting the user
// cron job list.
type curationSweeper struct {
	cfg        *config.Config
	pending    store.PendingMessageStore
	sched      curationScheduler
	agents     curationAgentResolver
	channels   curationChannelResolver
	sessions   curationSessionResetter
	provReg    curationProviderResolver
	loops      curationLoopResolver
	stopCh     chan struct{}
	ctx        context.Context // parent of every sweep; cancelled by Stop so an in-flight run aborts
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	lastFire   time.Time // last time the cadence fired (zero = never)
	tzWarnOnce sync.Once // warn at most once on an invalid timezone (poll runs every minute)
}

// newCurationSweeper constructs a sweeper. Dependencies mirror how
// startCronAndHeartbeat receives its deps from gateway.go.
func newCurationSweeper(
	cfg *config.Config,
	pending store.PendingMessageStore,
	sched curationScheduler,
	agents curationAgentResolver,
	channels curationChannelResolver,
	sess curationSessionResetter,
	provReg curationProviderResolver,
	loops curationLoopResolver,
) *curationSweeper {
	ctx, cancel := context.WithCancel(context.Background())
	return &curationSweeper{
		ctx:      ctx,
		cancel:   cancel,
		cfg:      cfg,
		pending:  pending,
		sched:    sched,
		agents:   agents,
		channels: channels,
		sessions: sess,
		provReg:  provReg,
		loops:    loops,
		stopCh:   make(chan struct{}),
	}
}

// routerCurationLoops resolves loops through the router the scheduler runs
// turns with.
func routerCurationLoops(router *agent.Router) curationLoopResolver {
	return func(ctx context.Context, agentKey string) (curationLoop, error) {
		ag, err := router.Get(ctx, agentKey)
		if err != nil {
			return nil, err
		}
		loop, ok := ag.(curationLoop)
		if !ok {
			return nil, fmt.Errorf("agent %s cannot be inspected", agentKey)
		}
		return loop, nil
	}
}

// Start launches the background poll loop. No-op if curation is disabled or the
// pending store is unavailable.
func (s *curationSweeper) Start() {
	if s.pending == nil {
		slog.Info("group curation sweep disabled: no pending message store")
		return
	}
	if !s.cfg.Channels.GroupCuration.IsEnabled() {
		slog.Info("group curation sweep disabled by config")
		return
	}
	s.wg.Add(1)
	go s.loop()
	slog.Info("group curation sweep started",
		"cadence", s.cfg.Channels.GroupCuration.EffectiveCadence(),
		"timezone", s.cfg.Channels.GroupCuration.EffectiveTimezone(s.cfg.Cron.DefaultTimezone),
	)
}

// Stop signals the poll loop to exit and waits for completion. Safe to call even
// if Start was a no-op.
func (s *curationSweeper) Stop() {
	select {
	case <-s.stopCh:
		// already closed
	default:
		close(s.stopCh)
	}
	// Abort an in-flight curation run: without this, wg.Wait() would block the
	// whole shutdown for up to curationRunTimeout (5 min). An aborted run never
	// trims (see curate), so pending messages stay for the next gateway start.
	s.cancel()
	s.wg.Wait()
	slog.Info("group curation sweep stopped")
}

// gc returns the group-curation config, never nil. When no curation.* keys are
// configured the config pointer is nil; the *GroupMemoryCurationConfig methods
// are nil-safe, but RAW field reads (Provider, Model) are not — so normalize to a
// zero-value struct here so every use site (including raw field access) is safe.
func (s *curationSweeper) gc() *config.GroupMemoryCurationConfig {
	if s.cfg != nil && s.cfg.Channels.GroupCuration != nil {
		return s.cfg.Channels.GroupCuration
	}
	return &config.GroupMemoryCurationConfig{}
}

// resolveCurator picks the agent that curates: the configured one, else the
// agent serving LINE WORKS, else the default agent (nil if even that fails).
// ok is false when an agent is configured but cannot be loaded; curating as
// another agent would put group history in a memory nobody chose.
func (s *curationSweeper) resolveCurator(ctx context.Context) (curator *store.AgentData, ok bool) {
	if key := s.gc().Agent; key != "" {
		if s.agents != nil {
			ag, err := s.agents.GetByKey(ctx, key)
			if err == nil && ag != nil {
				return ag, true
			}
			slog.Warn("group curation: configured curation.agent not found, not curating", "agent", key, "error", err)
		}
		return nil, false
	}
	source := "lineworks channel instance"
	curator = s.resolveChannelAgent(ctx)
	if curator == nil && s.agents != nil {
		source = "default agent"
		if ag, err := s.agents.GetDefault(ctx); err == nil {
			curator = ag
		}
		slog.Warn("group curation: no channel→agent mapping; using default agent — vault may not be written if its memory backend is not the vault")
	}
	if curator != nil {
		slog.Info("group curation: curation.agent not set, chose by fallback", "agent", curator.AgentKey, "source", source)
	}
	return curator, true
}

// resolveChannelAgent returns the agent of the LINE WORKS instance named like
// the channel type, else of the first LINE WORKS instance; nil when there is
// none.
func (s *curationSweeper) resolveChannelAgent(ctx context.Context) *store.AgentData {
	if s.channels == nil || s.agents == nil {
		return nil
	}
	instances, err := s.channels.ListEnabled(ctx)
	if err != nil {
		slog.Warn("group curation: list channel instances failed", "error", err)
		return nil
	}
	var match *store.ChannelInstanceData
	for i := range instances {
		if instances[i].ChannelType != curationChannelName {
			continue
		}
		if instances[i].Name == curationChannelName {
			match = &instances[i]
			break
		}
		if match == nil {
			match = &instances[i]
		}
	}
	if match == nil {
		return nil
	}
	ag, aerr := s.agents.GetByID(ctx, match.AgentID)
	if aerr != nil || ag == nil {
		slog.Warn("group curation: channel agent lookup failed",
			"channel", match.Name, "agent_id", match.AgentID, "error", aerr)
		return nil
	}
	return ag
}

// curatedChannelNames returns the pending channel names the sweep covers: the
// bare LINE WORKS type (rows recorded before history was named per instance) and
// the LINE WORKS instances of the curating agent. Other agents' instances are
// left alone: two bots in one group share a history key, so sweeping them would
// write one bot's conversation into the memory another reads. An instance can
// be named like the bare type; its rows are its own, so that name is covered
// only if the instance is one of the curator's. Without the instance list the
// owner of a name cannot be told, and nothing is covered.
func (s *curationSweeper) curatedChannelNames(ctx context.Context, curator *store.AgentData) map[string]bool {
	names := map[string]bool{curationChannelName: true}
	if s.channels == nil {
		return names
	}
	instances, err := s.channels.ListEnabled(ctx)
	if err != nil {
		slog.Warn("group curation: list channel instances failed, not curating", "error", err)
		return nil
	}
	typeNameTaken := false
	for _, inst := range instances {
		switch {
		case curator != nil && inst.ChannelType == curationChannelName && inst.AgentID == curator.ID:
			names[inst.Name] = true
		case inst.Name == curationChannelName:
			typeNameTaken = true
		}
	}
	if typeNameTaken {
		slog.Warn("group curation: an instance the curator does not run is named like the channel type, leaving its rows",
			"name", curationChannelName)
		delete(names, curationChannelName)
	}
	return names
}

func (s *curationSweeper) loop() {
	defer s.wg.Done()
	ticker := time.NewTicker(curationPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case now := <-ticker.C:
			if s.cadenceElapsed(now) {
				// Guard: a bug in a single sweep/curation must never crash the
				// whole gateway. Recover, log, and keep the ticker alive.
				func() {
					defer func() {
						if r := recover(); r != nil {
							slog.Error("group curation: sweep panic recovered", "panic", r)
						}
					}()
					s.sweep(s.ctx)
				}()
			}
		}
	}
}

// cadenceElapsed reports whether the configured cron cadence has fired since the
// last successful evaluation. It computes the next scheduled tick after lastFire
// (or process start) in the configured timezone and returns true once now has
// reached it, advancing lastFire to now.
func (s *curationSweeper) cadenceElapsed(now time.Time) bool {
	gc := s.gc()
	expr := gc.EffectiveCadence()
	tz := gc.EffectiveTimezone(s.cfg.Cron.DefaultTimezone)

	loc := time.Local
	if l, err := time.LoadLocation(tz); err == nil {
		loc = l
	} else {
		// Poll runs every minute; warn only once so an invalid tz does not spam.
		s.tzWarnOnce.Do(func() {
			slog.Warn("group curation: invalid timezone, falling back to local", "tz", tz, "error", err)
		})
	}

	anchor := s.lastFire
	if anchor.IsZero() {
		// First evaluation: anchor one poll interval back so a cadence boundary
		// that lands exactly at startup still fires, without back-firing for the
		// whole history.
		anchor = now.Add(-curationPollInterval)
	}

	next, err := gronx.NextTickAfter(expr, anchor.In(loc), false)
	if err != nil {
		slog.Warn("group curation: invalid cadence expression", "expr", expr, "error", err)
		return false
	}
	if !now.In(loc).Before(next) {
		s.lastFire = now
		return true
	}
	return false
}

// sweep enumerates qualifying LINE WORKS groups and curates each. This is the
// OUTER loop only — per-group curation is delegated to curate.
func (s *curationSweeper) sweep(ctx context.Context) {
	gc := s.gc()
	if !gc.IsEnabled() {
		return
	}

	// The pending message store is tenant-scoped and fail-closed: a nil tenant in
	// ctx makes ListGroups/ListByKey/DeleteByIDs error ("tenant_id required").
	// Resolve the default agent's tenant and inject it before any store read so
	// the whole sweep (ListGroups → curate's ListByKey → trim) shares one
	// tenant-scoped context. Fall back to MasterTenantID (the single-tenant
	// e-smith deployment writes pending under Master). Multi-tenant enumeration
	// (sweeping every tenant) is a followup.
	tenantID := store.MasterTenantID
	if s.agents != nil {
		if ag, aerr := s.agents.GetDefault(store.WithTenantID(ctx, store.MasterTenantID)); aerr == nil && ag != nil && ag.TenantID != uuid.Nil {
			tenantID = ag.TenantID
		}
	}
	ctx = store.WithTenantID(ctx, tenantID)

	groups, err := s.pending.ListGroups(ctx)
	if err != nil {
		slog.Warn("group curation: failed to list pending groups", "error", err)
		return
	}

	minPending := gc.EffectiveMinPending()
	curated := 0
	curator, ok := s.resolveCurator(ctx)
	if !ok {
		return
	}
	channelNames := s.curatedChannelNames(ctx, curator)
	// A group's rows can sit under several names (the channel type, then the
	// instance name). They share one memory file, so they are curated as one.
	var historyKeys []string
	groupNames := map[string][]string{}
	groupCount := map[string]int{}
	for _, g := range groups {
		if !channelNames[g.ChannelName] {
			continue
		}
		if _, seen := groupNames[g.HistoryKey]; !seen {
			historyKeys = append(historyKeys, g.HistoryKey)
		}
		groupNames[g.HistoryKey] = append(groupNames[g.HistoryKey], g.ChannelName)
		groupCount[g.HistoryKey] += g.MessageCount
	}
	for _, historyKey := range historyKeys {
		if ctx.Err() != nil {
			slog.Info("group curation: sweep stopped between groups (shutdown)", "groups_curated", curated)
			return
		}
		if groupCount[historyKey] < minPending {
			continue
		}
		if gc.IsGroupDisabled(historyKey) {
			slog.Debug("group curation: skipping disabled group", "history_key", historyKey)
			continue
		}
		s.curate(ctx, curator, historyKey, groupNames[historyKey])
		curated++
	}
	if curated > 0 {
		slog.Info("group curation sweep fired", "groups_curated", curated)
	}
}

// curationNoUpdateReply is the whole reply by which the curator states that
// there is nothing to record. It lets a run that wrote nothing trim anyway.
const curationNoUpdateReply = "CURATION_NO_UPDATE"

// curationExtraSystemPrompt is the curator instruction prompt. It is appended to
// the agent's normal system prompt for the curation turn only. Self-contained;
// in the spirit of hub-memory's curate-cowork prompt but not dependent on it.
const curationExtraSystemPrompt = "[Group Memory Curation]\n" +
	"You are curating the long-term memory of a LINE WORKS group chat. The user " +
	"message contains (1) the EXISTING curated LONGTERM.md for this group (may be " +
	"empty on first run) and (2) the recent un-curated group discussion.\n" +
	"Your task:\n" +
	"- DISCARD greetings, smalltalk, acknowledgements, and ephemeral chatter.\n" +
	"- EXTRACT only durable facts, decisions, preferences, naming rules/conventions, " +
	"commitments, and stable context worth remembering long-term.\n" +
	"- MERGE the extracted items into the existing LONGTERM content WITHOUT " +
	"duplicating anything already present. Refine or correct existing entries when " +
	"the new discussion supersedes them; otherwise leave them intact.\n" +
	"- WRITE the complete, merged result to LONGTERM.md using the write_file tool " +
	"(this is your group's curated index file). Do not write any other file.\n" +
	"- If there is nothing durable to add and nothing to correct, do not write any " +
	"file; reply with exactly " + curationNoUpdateReply + " and nothing else. Never " +
	"reply with it if a write failed or was refused.\n" +
	"Keep LONGTERM.md concise, well-organized, and in the language the group uses."

// curate curates a single group's pending discussion into its vault LONGTERM.md
// via an agent turn of curator, then trims pending on success.
//
// The vault write happens THROUGH the agent turn (the curator calls write_file →
// MemoryInterceptor → vault). curate never writes the vault directly. Scope is
// derived by the tool layer from ChannelType+PeerKind+ChatID, identical to the
// scope this function reads from to feed merge-delta.
func (s *curationSweeper) curate(ctx context.Context, curator *store.AgentData, historyKey string, channelNames []string) {
	gc := s.gc()

	// [1] Read the group's pending discussion.
	msgs, err := s.listPending(ctx, channelNames, historyKey)
	if err != nil {
		slog.Warn("group curation: failed to list pending messages",
			"history_key", historyKey, "error", err)
		return
	}
	if len(msgs) == 0 {
		return
	}

	// [2] The curating agent scopes the session, tenant and provider.
	agentKey := s.cfg.ResolveDefaultAgentID()
	var tenantID uuid.UUID
	if curator != nil {
		agentKey = curator.AgentKey
		tenantID = curator.TenantID
	}

	run := curationRun{
		channelNames: channelNames,
		historyKey:   historyKey,
		agentKey:     agentKey,
		scope:        tools.MemoryVaultSubdirFor(curationChannelName, "group", historyKey, ""),
		sessionKey:   sessions.BuildCronSessionKey(agentKey, "curation:"+historyKey),
		tenantID:     tenantID,
	}

	// [3] Resolve the curator provider override (cheap model), like cron/heartbeat.
	if gc.Provider != "" && s.provReg != nil {
		if prov, perr := s.provReg.GetForTenant(tenantID, gc.Provider); perr == nil {
			run.providerOverride = prov
		} else {
			slog.Warn("group curation: curator provider not in registry, using agent default",
				"provider", gc.Provider, "error", perr)
		}
	}

	// [4] Curate oldest first, one batch per turn, stopping at the first batch
	// that fails or cannot be shown to be recorded.
	for batch := 0; batch < gc.EffectiveMaxBatches() && len(msgs) > 0; batch++ {
		// Do not pay for a turn that could not record anything: it would be
		// kept pending and paid for again on every sweep. Asked before every
		// batch, as the loop can be rebuilt in between.
		loop, reason, err := s.recordingLoop(ctx, agentKey, tenantID, historyKey)
		if reason != "" {
			slog.Warn("group curation: not curating, LONGTERM.md cannot be written",
				"history_key", historyKey, "agent", agentKey, "reason", reason, "error", err)
			return
		}
		run.messageLimit = loop.MessageByteLimit()
		sent := s.curateBatch(ctx, run, batch, msgs)
		if sent == 0 {
			return
		}
		msgs = msgs[sent:]
	}
	if len(msgs) > 0 {
		slog.Info("group curation: batch limit reached, rest waits for the next sweep",
			"history_key", historyKey, "waiting", len(msgs))
	}
}

// recordingLoop returns the loop a turn of agentKey would run on, or why such a
// turn could not write the group's LONGTERM.md.
func (s *curationSweeper) recordingLoop(ctx context.Context, agentKey string, tenantID uuid.UUID, historyKey string) (curationLoop, string, error) {
	if s.vaultDir() == "" {
		return nil, "no memory vault configured", nil
	}
	if s.loops == nil {
		return nil, "cannot load the curating agent", nil
	}
	if tenantID != uuid.Nil {
		ctx = store.WithTenantID(ctx, tenantID)
	}
	loop, err := s.loops(ctx, agentKey)
	if err != nil {
		return nil, "cannot load the curating agent", err
	}
	if !loop.WritesVaultMemory() {
		return nil, "the curating agent does not write memory to the vault", nil
	}
	req := &agent.RunRequest{Channel: curationChannelName, ChannelType: curationChannelName, ChatID: historyKey, PeerKind: "group"}
	if !loop.OffersTool(req, "write_file") {
		return nil, "write_file not available to the curating agent", nil
	}
	return loop, "", nil
}

// curationRun is what every batch of one group's curation shares.
type curationRun struct {
	channelNames                  []string
	historyKey, scope, sessionKey string
	agentKey                      string
	tenantID                      uuid.UUID
	providerOverride              providers.Provider
	messageLimit                  int // bytes the curator's loop takes untruncated
}

// listPending returns the group's pending messages under all of its names as
// one series, oldest first (the order each store query already uses).
func (s *curationSweeper) listPending(ctx context.Context, channelNames []string, historyKey string) ([]store.PendingMessage, error) {
	var all []store.PendingMessage
	for _, name := range channelNames {
		msgs, err := s.pending.ListByKey(ctx, name, historyKey)
		if err != nil {
			return nil, err
		}
		all = append(all, msgs...)
	}
	if len(channelNames) > 1 {
		slices.SortStableFunc(all, func(a, b store.PendingMessage) int {
			return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), bytes.Compare(a.ID[:], b.ID[:]))
		})
	}
	return all, nil
}

// curateBatch runs one curation turn over the oldest of msgs and, if it
// succeeds, trims what it carried. It returns how many messages that was;
// 0 means stop here and leave the rest untouched.
func (s *curationSweeper) curateBatch(ctx context.Context, run curationRun, batch int, msgs []store.PendingMessage) int {
	gc := s.gc()
	historyKey := run.historyKey

	// [5] Read LONGTERM.md as the previous batch left it, to merge into.
	existingLongterm := ""
	stampBefore, stampErr := "", error(nil)
	vaultDir := s.vaultDir()
	if vaultDir != "" {
		stampBefore, stampErr = tools.MemoryVaultIndexStamp(vaultDir, run.scope)
		if content, _, rerr := tools.ReadMemoryVaultIndexForScope(
			vaultDir, run.scope, curationVaultMaxLines, curationVaultMaxBytes,
		); rerr != nil {
			slog.Warn("group curation: failed to read existing LONGTERM",
				"history_key", historyKey, "scope", run.scope, "error", rerr)
		} else {
			existingLongterm = content
		}
	}

	// [6] Build the curator message: existing LONGTERM + as much of the pending
	// discussion as one turn can carry.
	maxBytes := min(s.maxMessageBytes(), run.messageLimit)
	message, sent := buildCurationBatch(existingLongterm, msgs, gc.EffectiveBatchSize(), maxBytes)
	if sent == 0 {
		slog.Warn("group curation: LONGTERM.md leaves no room for messages, not curating",
			"history_key", historyKey, "max_message_chars", maxBytes)
		return 0
	}

	// [7] Build the run context (tenant-scoped, timeout-bounded).
	runCtx, cancel := context.WithTimeout(ctx, curationRunTimeout)
	defer cancel()
	if run.tenantID != uuid.Nil {
		runCtx = store.WithTenantID(runCtx, run.tenantID)
	}

	// [8] Reset the curation session so a prior turn does not pollute context.
	if s.sessions != nil {
		s.sessions.Reset(runCtx, run.sessionKey)
		if serr := s.sessions.Save(runCtx, run.sessionKey); serr != nil {
			slog.Debug("group curation: session save failed", "error", serr)
		}
	}

	// [9] Schedule the curation turn through the cron lane and wait.
	runID := "curation:" + historyKey
	if batch > 0 {
		runID = fmt.Sprintf("%s:%d", runID, batch+1)
	}
	outCh := s.sched.Schedule(runCtx, scheduler.LaneCron, agent.RunRequest{
		SessionKey:        run.sessionKey,
		Message:           message,
		Channel:           curationChannelName,
		ChannelType:       curationChannelName,
		ChatID:            historyKey,
		PeerKind:          "group",
		UserID:            "system:curation",
		RunID:             runID,
		ExtraSystemPrompt: curationExtraSystemPrompt,
		ModelOverride:     gc.Model,
		ProviderOverride:  run.providerOverride,
		Stream:            false,
		TraceName:         "Curation [" + historyKey + "]",
		TraceTags:         []string{"curation"},
	})

	var outcome scheduler.RunOutcome
	select {
	case outcome = <-outCh:
	case <-runCtx.Done():
		if ctx.Err() != nil {
			slog.Warn("group curation: run aborted by shutdown, not trimming", "history_key", historyKey)
			return 0
		}
		slog.Warn("group curation: run timed out, not trimming",
			"history_key", historyKey, "timeout", curationRunTimeout)
		return 0
	}
	if outcome.Err != nil {
		// Do NOT trim on failure — retry on the next cadence.
		slog.Warn("group curation: run failed, not trimming",
			"history_key", historyKey, "error", outcome.Err)
		return 0
	}

	// [10] Trim ONLY after a successful run that was not aborted by shutdown
	// (the result may have raced the stop signal).
	if ctx.Err() != nil {
		slog.Warn("group curation: shutdown during result handling, not trimming", "history_key", historyKey)
		return 0
	}
	// A run can end without error yet record nothing, so require evidence.
	reason := "cannot check LONGTERM.md before the run"
	if stampErr == nil {
		reason = s.keepPendingReason(vaultDir, run.scope, stampBefore, outcome.Result, func() string {
			// The turn may have run on a loop rebuilt while it was queued.
			_, why, _ := s.recordingLoop(ctx, run.agentKey, run.tenantID, historyKey)
			return why
		})
	}
	if reason != "" {
		slog.Warn("group curation: not trimming", "history_key", historyKey, "reason", reason)
		return 0
	}
	if !s.trimBatch(ctx, run.channelNames, historyKey, msgs[:sent], gc.EffectiveKeepRecent()) {
		return 0
	}
	return sent
}

// keepPendingReason says why an error-free run must still keep its pending
// messages; "" means they may be trimmed, either because the run wrote
// LONGTERM.md or because it stated there was nothing to record while it could
// still have written (cannotWrite returns ""). The reason is logged, so it never
// carries reply or message text.
func (s *curationSweeper) keepPendingReason(vaultDir, scope, stampBefore string, result *agent.RunResult, cannotWrite func() string) string {
	switch {
	case vaultDir == "": // reloaded away since the pre-run check
		return "no memory vault configured"
	case result == nil:
		return "no run result"
	case result.LoopKilled || result.StopReason != "":
		return "run ended early"
	}
	stamp, err := tools.MemoryVaultIndexStamp(vaultDir, scope)
	switch {
	case err != nil:
		return "cannot check LONGTERM.md after the run"
	case stamp != "" && stamp != stampBefore:
		return ""
	case strings.TrimSpace(result.Content) != curationNoUpdateReply:
		return "LONGTERM.md not written and no no-update reply"
	}
	return cannotWrite()
}

// trimBatch deletes the messages of a curated batch, except those among the most
// recent keepRecent of the group. The deletion is the watermark — no summary row
// is inserted (the curated content already lives in the vault). Keeping the most
// recent keepRecent preserves continuity so the next mention's BuildContext still
// has recent turns. It reports false when the store could not be trimmed.
//
// IMPORTANT: it lists the pending set FRESH (rather than trusting the snapshot
// taken before the run) so messages that arrived during the curation turn are
// counted as "recent", and it never deletes a message the batch did not carry.
func (s *curationSweeper) trimBatch(ctx context.Context, channelNames []string, historyKey string, batch []store.PendingMessage, keepRecent int) bool {
	if keepRecent <= 0 {
		keepRecent = curationFallbackKeepRecent
	}
	current, err := s.listPending(ctx, channelNames, historyKey)
	if err != nil {
		slog.Warn("group curation: trim re-list failed, leaving pending intact",
			"history_key", historyKey, "error", err)
		return false
	}
	if len(current) <= keepRecent {
		return true // nothing to trim
	}
	curated := make(map[uuid.UUID]bool, len(batch))
	for _, m := range batch {
		curated[m.ID] = true
	}
	// listPending is ascending by created_at, so the oldest are at the front.
	var ids []uuid.UUID
	for _, m := range current[:len(current)-keepRecent] {
		if curated[m.ID] {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return true
	}
	if derr := s.pending.DeleteByIDs(ctx, ids); derr != nil {
		slog.Warn("group curation: trim delete failed",
			"history_key", historyKey, "error", derr)
		return false
	}
	slog.Info("group curation: curated + trimmed",
		"history_key", historyKey,
		"deleted", len(ids),
		"kept", keepRecent,
	)
	return true
}

// maxMessageBytes is the configured message limit, as currently loaded.
func (s *curationSweeper) maxMessageBytes() int {
	if s.cfg != nil && s.cfg.Gateway.MaxMessageChars > 0 {
		return s.cfg.Gateway.MaxMessageChars
	}
	return config.DefaultMaxMessageChars
}

const (
	curationCutMark = " [cut]\n"
	// curationMinLineBytes is the least room worth spending on a cut message.
	curationMinLineBytes = 256
)

// buildCurationBatch builds a message from the oldest of msgs holding at most
// batchSize of them in at most maxBytes, and says how many it holds. A first
// message too long on its own is cut, so it cannot block the group forever (the
// archive keeps it whole). It holds none when there is no room left.
func buildCurationBatch(existingLongterm string, msgs []store.PendingMessage, batchSize, maxBytes int) (string, int) {
	message := buildCurationMessage(existingLongterm, nil)
	n := 0
	for n < len(msgs) && n < batchSize {
		line := curationLine(msgs[n])
		if room := maxBytes - len(message); len(line) > room {
			if n > 0 || room < curationMinLineBytes {
				break
			}
			cut := room - len(curationCutMark)
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			line = line[:cut] + curationCutMark
		}
		message += line
		n++
	}
	return message, n
}

// curationLine renders one pending message of the discussion.
func curationLine(m store.PendingMessage) string {
	sender := m.Sender
	if sender == "" {
		sender = m.SenderID
	}
	if m.IsSummary {
		sender = "[previous summary]"
	}
	ts := ""
	if !m.CreatedAt.IsZero() {
		ts = fmt.Sprintf(" [%s]", m.CreatedAt.Format("2006-01-02 15:04"))
	}
	return fmt.Sprintf("%s%s: %s\n", sender, ts, m.Body)
}

// vaultDir returns the deployment-global memory vault root, or "" if unset.
func (s *curationSweeper) vaultDir() string {
	if s.cfg == nil || s.cfg.Agents.Defaults.Memory == nil {
		return ""
	}
	return config.ExpandHome(s.cfg.Agents.Defaults.Memory.VaultDir)
}

// buildCurationMessage renders the curator user message: the existing curated
// LONGTERM (for merge-delta) followed by the recent un-curated discussion.
func buildCurationMessage(existingLongterm string, msgs []store.PendingMessage) string {
	var sb strings.Builder
	sb.WriteString("## Existing LONGTERM.md (merge into this — do not duplicate)\n")
	if strings.TrimSpace(existingLongterm) == "" {
		sb.WriteString("(empty — this is the first curation for this group)\n")
	} else {
		sb.WriteString(existingLongterm)
		if !strings.HasSuffix(existingLongterm, "\n") {
			sb.WriteString("\n")
		}
	}
	sb.WriteString("\n## Recent group discussion to curate\n")
	for _, m := range msgs {
		sb.WriteString(curationLine(m))
	}
	return sb.String()
}
