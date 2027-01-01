package line

import (
	"encoding/json"
	"fmt"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// lineCreds maps the encrypted credentials JSON of a channel instance.
type lineCreds struct {
	ChannelAccessToken string `json:"channel_access_token"`
	ChannelSecret      string `json:"channel_secret"`
}

// lineInstanceConfig maps the non-secret config JSONB of a channel instance.
type lineInstanceConfig struct {
	AllowFrom      []string                   `json:"allow_from,omitempty"`
	DMPolicy       string                     `json:"dm_policy,omitempty"`
	GroupPolicy    string                     `json:"group_policy,omitempty"`
	RequireMention *bool                      `json:"require_mention,omitempty"`
	HistoryLimit   *int                       `json:"history_limit,omitempty"`
	BlockReply     *bool                      `json:"block_reply,omitempty"`
	ChatBehavior   *config.ChatBehaviorConfig `json:"chat_behavior,omitempty"`
}

// parseInstance decodes instance credentials and config into a channel config.
func parseInstance(creds, cfg json.RawMessage) (config.LineConfig, error) {
	var c lineCreds
	if len(creds) > 0 {
		if err := json.Unmarshal(creds, &c); err != nil {
			return config.LineConfig{}, fmt.Errorf("decode line credentials: %w", err)
		}
	}
	var ic lineInstanceConfig
	if len(cfg) > 0 {
		if err := json.Unmarshal(cfg, &ic); err != nil {
			return config.LineConfig{}, fmt.Errorf("decode line config: %w", err)
		}
	}

	out := config.LineConfig{
		Enabled:            true,
		ChannelAccessToken: c.ChannelAccessToken,
		ChannelSecret:      c.ChannelSecret,
		AllowFrom:          ic.AllowFrom,
		DMPolicy:           ic.DMPolicy,
		GroupPolicy:        ic.GroupPolicy,
		RequireMention:     ic.RequireMention,
		HistoryLimit:       ic.HistoryLimit,
		BlockReply:         ic.BlockReply,
		ChatBehavior:       ic.ChatBehavior,
	}
	// Secure default: DB instances require pairing for groups.
	if out.GroupPolicy == "" {
		out.GroupPolicy = "pairing"
	}
	return out, nil
}

// FactoryWithPendingStore returns a ChannelFactory with persistent group
// history. mediaURL publishes local files to LINE; it may be nil.
func FactoryWithPendingStore(pendingStore store.PendingMessageStore, mediaURL MediaURLFunc) channels.ChannelFactory {
	return func(name string, creds json.RawMessage, cfg json.RawMessage,
		msgBus *bus.MessageBus, pairingSvc store.PairingStore) (channels.Channel, error) {

		lineCfg, err := parseInstance(creds, cfg)
		if err != nil {
			return nil, err
		}
		ch, err := New(lineCfg, msgBus, pairingSvc, pendingStore, mediaURL)
		if err != nil {
			return nil, err
		}
		ch.SetName(name)
		return ch, nil
	}
}
