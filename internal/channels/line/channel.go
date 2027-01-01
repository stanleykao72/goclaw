// Package line connects GoClaw agents to LINE through the Messaging API:
// inbound events arrive on a webhook shared by all LINE instances, replies go
// out through the reply API (free) with a push fallback.
package line

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/line/line-bot-sdk-go/v7/linebot"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/safego"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

const (
	maxTextUnits        = 5000             // per text message, in UTF-16 code units
	maxMessagesPerCall  = 5                // message objects per reply or push call
	replyTokenTTL       = 50 * time.Second // LINE: use within one minute of the webhook
	dedupTTL            = 10 * time.Minute // redelivered webhook events
	nameCacheTTL        = 1 * time.Hour
	sweepInterval       = 1 * time.Minute
	apiTimeout          = 30 * time.Second
	hookDrainTimeout    = 3 * time.Second
	pairingDebounceTime = 60 * time.Second
	defaultHistoryLimit = 50
	mediaMaxBytes       = int64(20 * 1024 * 1024)
	loadingPath         = "/v2/bot/chat/loading/start" // not covered by the SDK
	loadingSeconds      = 60
)

// MediaURLFunc turns a local file path into an HTTPS URL that LINE can fetch.
// It reports false when the file cannot be published. LINE has no upload API,
// so this is the only way to deliver a file that lives on the gateway.
type MediaURLFunc func(path string) (string, bool)

type replyTokenEntry struct {
	token      string
	receivedAt time.Time
}

type nameEntry struct {
	name      string
	fetchedAt time.Time
}

// Channel is one LINE Messaging API channel (one LINE Official Account).
type Channel struct {
	*channels.BaseChannel
	cfg        config.LineConfig
	bot        *linebot.Client
	httpClient *http.Client
	apiBase    string
	mediaURL   MediaURLFunc // nil = local files cannot be sent

	replyTokens sync.Map // chatID → replyTokenEntry
	seenEvents  sync.Map // webhook event ID → time.Time
	names       sync.Map // chatID + "/" + userID → nameEntry

	// hooks are MessageHook plugins registered via RegisterHook before Start;
	// not mutated afterwards.
	hooks []MessageHook

	// Lifecycle. runCtx is the parent of all background work; Stop cancels it.
	// It is nil before Start, so unit tests can use the fan-out helpers alone.
	lifecycleMu sync.Mutex
	runCtx      context.Context
	cancelRun   context.CancelFunc
	stopped     bool
	wg          sync.WaitGroup
}

// Compile-time interface assertions.
var (
	_ channels.Channel             = (*Channel)(nil)
	_ channels.WebhookChannel      = (*Channel)(nil)
	_ channels.BlockReplyChannel   = (*Channel)(nil)
	_ channels.ChatBehaviorChannel = (*Channel)(nil)
	_ channels.PendingCompactable  = (*Channel)(nil)
	_ LineSender                   = (*Channel)(nil)
)

// New creates a LINE channel from config.json or a DB instance. mediaURL may be nil.
func New(cfg config.LineConfig, msgBus *bus.MessageBus, pairingSvc store.PairingStore,
	pendingStore store.PendingMessageStore, mediaURL MediaURLFunc) (*Channel, error) {
	return newChannel(cfg, msgBus, pairingSvc, pendingStore, mediaURL, linebot.APIEndpointBase, linebot.APIEndpointBaseData)
}

func newChannel(cfg config.LineConfig, msgBus *bus.MessageBus, pairingSvc store.PairingStore,
	pendingStore store.PendingMessageStore, mediaURL MediaURLFunc, apiBase, dataBase string) (*Channel, error) {

	if cfg.ChannelAccessToken == "" || cfg.ChannelSecret == "" {
		return nil, errors.New("line channel_access_token and channel_secret are required")
	}
	httpClient := &http.Client{Timeout: apiTimeout}
	bot, err := linebot.New(cfg.ChannelSecret, cfg.ChannelAccessToken,
		linebot.WithHTTPClient(httpClient),
		linebot.WithEndpointBase(apiBase),
		linebot.WithEndpointBaseData(dataBase))
	if err != nil {
		return nil, fmt.Errorf("create line client: %w", err)
	}

	base := channels.NewBaseChannel(channels.TypeLine, msgBus, cfg.AllowFrom)
	base.ValidatePolicy(cfg.DMPolicy, cfg.GroupPolicy)

	requireMention := true
	if cfg.RequireMention != nil {
		requireMention = *cfg.RequireMention
	}
	historyLimit := defaultHistoryLimit
	if cfg.HistoryLimit != nil {
		historyLimit = *cfg.HistoryLimit
	}

	ch := &Channel{
		BaseChannel: base,
		cfg:         cfg,
		bot:         bot,
		httpClient:  httpClient,
		apiBase:     apiBase,
		mediaURL:    mediaURL,
	}
	ch.SetRequireMention(requireMention)
	ch.SetPairingService(pairingSvc)
	ch.SetGroupHistory(channels.MakeHistory(channels.TypeLine, pendingStore, base.TenantID()))
	ch.SetHistoryLimit(historyLimit)
	return ch, nil
}

// RegisterHook appends a MessageHook to the channel's fan-out list. Must be
// called before Start. Not safe for concurrent use.
func (c *Channel) RegisterHook(h MessageHook) {
	if h == nil {
		return
	}
	c.hooks = append(c.hooks, h)
}

// Start checks the access token and begins accepting webhook deliveries.
func (c *Channel) Start(ctx context.Context) error {
	c.MarkStarting("Connecting to LINE")

	info, err := c.bot.GetBotInfo().WithContext(ctx).Do()
	if err != nil {
		if apiErrorCode(err) == http.StatusUnauthorized {
			c.MarkFailed("LINE rejected the access token", err.Error(), channels.ChannelFailureKindAuth, false)
		} else {
			c.MarkFailed("Cannot reach LINE", err.Error(), channels.ChannelFailureKindNetwork, true)
		}
		return fmt.Errorf("line bot info: %w", err)
	}
	if err := globalRouter.register(c); err != nil {
		c.MarkFailed("LINE channel already in use", err.Error(), channels.ChannelFailureKindConfig, false)
		return err
	}

	// Derived from Background, not ctx: Stop owns cancellation.
	runCtx, cancel := context.WithCancel(context.Background())
	c.lifecycleMu.Lock()
	c.runCtx, c.cancelRun, c.stopped = runCtx, cancel, false
	c.lifecycleMu.Unlock()

	c.GroupHistory().StartFlusher()
	c.spawn("sweep", c.sweepLoop)

	for _, h := range c.hooks {
		if lc, ok := h.(Lifecycle); ok {
			if err := lc.Start(ctx); err != nil {
				slog.Error("line: hook Start failed", "channel", c.Name(), "error", err)
			}
		}
	}

	c.SetRunning(true)
	slog.Info("line channel started", "channel", c.Name(), "bot", info.BasicID, "hooks", len(c.hooks))
	return nil
}

// Stop stops accepting deliveries, cancels in-flight work, stops Lifecycle
// hooks in reverse registration order and waits briefly for the rest to drain.
// A hook that ignores its context is abandoned after hookDrainTimeout.
func (c *Channel) Stop(_ context.Context) error {
	globalRouter.unregister(c)
	c.SetRunning(false)

	// cancelRun is set only by a successful Start; StopFlusher without a
	// running flusher would block. Taking it makes a repeated Stop a no-op.
	c.lifecycleMu.Lock()
	cancel := c.cancelRun
	c.cancelRun = nil
	c.stopped = true
	c.lifecycleMu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	c.GroupHistory().StopFlusher()

	for _, v := range slices.Backward(c.hooks) {
		if lc, ok := v.(Lifecycle); ok {
			if err := lc.Stop(); err != nil {
				slog.Error("line: hook Stop failed", "channel", c.Name(), "error", err)
			}
		}
	}

	drained := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(hookDrainTimeout):
		slog.Warn("line: background work did not drain in time", "channel", c.Name())
	}
	slog.Info("line channel stopped", "channel", c.Name())
	return nil
}

// spawn runs fn in a goroutine that Stop waits for. Work that arrives after
// Stop is dropped.
func (c *Channel) spawn(name string, fn func()) {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.stopped {
		return
	}
	c.wg.Go(func() {
		defer safego.Recover(nil, "component", "line_"+name)
		fn()
	})
}

// runContext returns the context background work runs under.
func (c *Channel) runContext() context.Context {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.runCtx != nil {
		return c.runCtx
	}
	return context.Background()
}

func (c *Channel) sweepLoop() {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	done := c.runContext().Done()
	for {
		select {
		case <-done:
			return
		case now := <-ticker.C:
			c.sweep(now)
		}
	}
}

// sweep evicts expired entries, among them reply tokens of chats that never
// got a reply.
func (c *Channel) sweep(now time.Time) {
	c.replyTokens.Range(func(k, v any) bool {
		if now.Sub(v.(replyTokenEntry).receivedAt) > replyTokenTTL {
			c.replyTokens.CompareAndDelete(k, v)
		}
		return true
	})
	c.seenEvents.Range(func(k, v any) bool {
		if now.Sub(v.(time.Time)) > dedupTTL {
			c.seenEvents.Delete(k)
		}
		return true
	})
	c.names.Range(func(k, v any) bool {
		if now.Sub(v.(nameEntry).fetchedAt) > nameCacheTTL {
			c.names.CompareAndDelete(k, v)
		}
		return true
	})
}

// WebhookHandler returns the webhook path and the router shared by all LINE
// instances. Only the first call gets the route; later ones get ("", nil).
func (c *Channel) WebhookHandler() (string, http.Handler) {
	return globalRouter.webhookRoute()
}

// BlockReplyEnabled returns the per-channel block_reply override.
func (c *Channel) BlockReplyEnabled() *bool { return c.cfg.BlockReply }

// ChatBehaviorConfig returns the per-channel chat_behavior override.
func (c *Channel) ChatBehaviorConfig() *config.ChatBehaviorConfig { return c.cfg.ChatBehavior }

// SetPendingCompaction configures LLM-based auto-compaction for pending messages.
func (c *Channel) SetPendingCompaction(cfg *channels.CompactionConfig) {
	c.GroupHistory().SetCompactionConfig(cfg)
}

// SetPendingHistoryTenantID propagates tenant_id to the pending history for DB operations.
func (c *Channel) SetPendingHistoryTenantID(id uuid.UUID) {
	c.GroupHistory().SetTenantID(id)
}

// apiErrorCode returns the HTTP status of a LINE API error, or 0.
func apiErrorCode(err error) int {
	if apiErr, ok := errors.AsType[*linebot.APIError](err); ok {
		return apiErr.Code
	}
	return 0
}
