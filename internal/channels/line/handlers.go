package line

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/line/line-bot-sdk-go/v7/linebot"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/channels/media"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/systemmessages"
)

// fanOut runs deliver once per registered hook, each in its own goroutine, so
// a slow or failing hook cannot hold up the others. Errors are logged only.
func (c *Channel) fanOut(event string, deliver func(context.Context, MessageHook) error) {
	ctx := c.runContext()
	for _, h := range c.hooks {
		c.spawn("hook", func() {
			if err := deliver(ctx, h); err != nil {
				slog.Error("line: hook failed", "event", event, "error", err)
			}
		})
	}
}

func (c *Channel) fanOutAudio(ev AudioEvent) {
	c.fanOut("audio", func(ctx context.Context, h MessageHook) error { return h.OnAudio(ctx, ev) })
}

func (c *Channel) fanOutText(ev TextEvent) {
	c.fanOut("text", func(ctx context.Context, h MessageHook) error { return h.OnText(ctx, ev) })
}

func (c *Channel) fanOutPostback(ev PostbackEvent) {
	c.fanOut("postback", func(ctx context.Context, h MessageHook) error { return h.OnPostback(ctx, ev) })
}

// classifySource derives (userID, chatID, peerKind) from a LINE event source.
// peerKind is "direct" for 1:1 chats and "group" for groups and multi-person
// rooms. An unrecognised source returns an empty peerKind so callers can drop it.
func classifySource(src *linebot.EventSource) (userID, chatID, peerKind string) {
	if src == nil {
		return "", "", ""
	}
	switch src.Type {
	case linebot.EventSourceTypeUser:
		return src.UserID, src.UserID, "direct"
	case linebot.EventSourceTypeGroup:
		return src.UserID, src.GroupID, "group"
	case linebot.EventSourceTypeRoom:
		return src.UserID, src.RoomID, "group"
	}
	return "", "", ""
}

// handleEvent processes one verified webhook event.
func (c *Channel) handleEvent(ev inboundEvent) {
	isPostback := ev.Type == linebot.EventTypePostback && ev.Postback != nil
	if !isPostback && ev.Type != linebot.EventTypeMessage {
		return
	}
	// In standby mode another module answers this chat.
	if ev.Mode == linebot.EventModeStandby {
		return
	}
	userID, chatID, peerKind := classifySource(ev.Source)
	if peerKind == "" || userID == "" || chatID == "" {
		return
	}
	// LINE redelivers events it considers undelivered under the same event ID.
	if ev.WebhookEventID != "" {
		if _, seen := c.seenEvents.LoadOrStore(ev.WebhookEventID, time.Now()); seen {
			return
		}
	}

	ctx := store.WithTenantID(c.runContext(), c.TenantID())
	isDM := peerKind == "direct"
	addressed := isDM || isPostback || len(ev.selfMentions) > 0 || !c.RequireMention()
	if addressed {
		// Before the policy check: the pairing prompt is a reply too.
		c.storeReplyToken(chatID, ev.ReplyToken)
	}
	if !c.allowed(ctx, userID, chatID, isDM, addressed) {
		return
	}

	if isPostback {
		c.fanOutPostback(PostbackEvent{
			UserID:     userID,
			ChatID:     chatID,
			Data:       ev.Postback.Data,
			ReplyToken: ev.ReplyToken,
		})
		return
	}
	c.handleMessage(ctx, ev, userID, chatID, peerKind, addressed)
}

func (c *Channel) handleMessage(ctx context.Context, ev inboundEvent, userID, chatID, peerKind string, addressed bool) {
	var content, messageID string
	var item *media.MediaInfo

	switch msg := ev.Message.(type) {
	case *linebot.TextMessage:
		messageID = msg.ID
		content = strings.TrimSpace(stripSelfMentions(msg.Text, ev.selfMentions))
		c.fanOutText(TextEvent{UserID: userID, ChatID: chatID, Text: msg.Text, ReplyToken: ev.ReplyToken})
	case *linebot.ImageMessage:
		messageID = msg.ID
		item = c.downloadMedia(ctx, msg.ID, media.TypeImage)
	case *linebot.AudioMessage:
		messageID = msg.ID
		item = c.downloadMedia(ctx, msg.ID, media.TypeAudio)
		// Hooks take ownership of the audio file; without hooks the agent gets it.
		if item != nil && len(c.hooks) > 0 {
			c.fanOutAudio(AudioEvent{
				UserID:      userID,
				ChatID:      chatID,
				MessageID:   msg.ID,
				ContentType: item.ContentType,
				TempPath:    item.FilePath,
			})
			return
		}
	default:
		return
	}

	var files []bus.MediaFile
	if item != nil {
		content = media.BuildMediaTags([]media.MediaInfo{*item})
		files = append(files, bus.MediaFile{Path: item.FilePath, MimeType: item.ContentType, Filename: item.FileName})
	}
	if content == "" {
		return
	}

	isDM := peerKind == "direct"
	displayName := c.resolveName(ctx, ev.Source)

	if !addressed {
		var paths []string
		for _, f := range files {
			paths = append(paths, f.Path)
		}
		c.GroupHistory().Record(chatID, channels.HistoryEntry{
			Sender:    displayName,
			SenderID:  userID,
			Body:      content,
			Media:     paths,
			Timestamp: ev.Timestamp,
			MessageID: messageID,
		}, c.HistoryLimit())
		if cc := c.ContactCollector(); cc != nil {
			cc.EnsureContact(ctx, c.Type(), c.Name(), userID, userID, displayName, "", "group", "user", "", "")
		}
		return
	}

	if isDM {
		c.spawn("loading", func() { c.showLoading(ctx, userID) })
	} else {
		content = fmt.Sprintf("[From: %s]\n%s", displayName, content)
		if c.HistoryLimit() > 0 {
			for _, p := range c.GroupHistory().CollectMedia(chatID) {
				files = append(files, bus.MediaFile{Path: p, MimeType: media.DetectMIMEType(p)})
			}
			content = c.GroupHistory().BuildContext(chatID, content, c.HistoryLimit())
		}
	}

	metadata := map[string]string{
		"message_id":   messageID,
		"user_id":      userID,
		"display_name": channels.SanitizeDisplayName(displayName),
		"is_dm":        strconv.FormatBool(isDM),
	}
	c.HandleAuthorizedMessageMedia(userID, chatID, content, files, metadata, peerKind)
	if !isDM {
		c.GroupHistory().Clear(chatID)
	}
}

// stripSelfMentions removes the @mentions of the bot. LINE reports positions in
// UTF-16 code units. A span that does not start with "@" is left alone.
func stripSelfMentions(text string, mentions []mentionSpan) string {
	if len(mentions) == 0 {
		return text
	}
	units := utf16.Encode([]rune(text))
	drop := make([]bool, len(units))
	for _, m := range mentions {
		end := m.Index + m.Length
		if m.Index < 0 || m.Length <= 0 || end > len(units) || units[m.Index] != '@' {
			continue
		}
		for i := m.Index; i < end; i++ {
			drop[i] = true
		}
	}
	kept := units[:0]
	for i, u := range units {
		if !drop[i] {
			kept = append(kept, u)
		}
	}
	return string(utf16.Decode(kept))
}

// downloadMedia stores the content of a message in a temp file. It returns nil
// when the download fails; the failure is logged.
func (c *Channel) downloadMedia(ctx context.Context, messageID, kind string) *media.MediaInfo {
	item, err := c.fetchContent(ctx, messageID, kind)
	if err != nil {
		slog.Warn("line: media download failed", "channel", c.Name(), "message_id", messageID, "error", err)
		return nil
	}
	return item
}

func (c *Channel) fetchContent(ctx context.Context, messageID, kind string) (*media.MediaInfo, error) {
	resp, err := c.bot.GetMessageContent(messageID).WithContext(ctx).Do()
	if err != nil {
		return nil, err
	}
	defer resp.Content.Close()

	contentType, _, err := mime.ParseMediaType(resp.ContentType)
	if err != nil {
		contentType = resp.ContentType
	}
	ext := audioExtForContentType(contentType)
	if kind == media.TypeImage {
		ext = imageExtForContentType(contentType)
	}

	tmp, err := os.CreateTemp("", "line-"+kind+"-*"+ext)
	if err != nil {
		return nil, fmt.Errorf("create temp file: %w", err)
	}
	n, err := io.Copy(tmp, io.LimitReader(resp.Content, mediaMaxBytes+1))
	err = errors.Join(err, tmp.Close())
	if err == nil && n > mediaMaxBytes {
		err = fmt.Errorf("content exceeds %d bytes", mediaMaxBytes)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return nil, err
	}
	return &media.MediaInfo{
		Type:        kind,
		FilePath:    tmp.Name(),
		ContentType: contentType,
		FileName:    kind + ext,
		FileSize:    n,
	}, nil
}

// imageExtForContentType falls back to .jpg so vision providers always get a
// recognisable extension.
func imageExtForContentType(contentType string) string {
	switch contentType {
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	}
	return ".jpg"
}

// audioExtForContentType falls back to .m4a, the format LINE apps record in.
func audioExtForContentType(contentType string) string {
	switch contentType {
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	}
	return ".m4a"
}

// resolveName returns the sender's LINE display name, or the user ID when the
// lookup fails.
func (c *Channel) resolveName(ctx context.Context, src *linebot.EventSource) string {
	userID, chatID, _ := classifySource(src)
	key := chatID + "/" + userID
	if v, ok := c.names.Load(key); ok && time.Since(v.(nameEntry).fetchedAt) < nameCacheTTL {
		return v.(nameEntry).name
	}

	var profile *linebot.UserProfileResponse
	var err error
	switch src.Type {
	case linebot.EventSourceTypeGroup:
		profile, err = c.bot.GetGroupMemberProfile(src.GroupID, userID).WithContext(ctx).Do()
	case linebot.EventSourceTypeRoom:
		profile, err = c.bot.GetRoomMemberProfile(src.RoomID, userID).WithContext(ctx).Do()
	default:
		profile, err = c.bot.GetProfile(userID).WithContext(ctx).Do()
	}
	if err != nil || profile.DisplayName == "" {
		slog.Debug("line: profile lookup failed", "channel", c.Name(), "error", err)
		return userID
	}
	c.names.Store(key, nameEntry{name: profile.DisplayName, fetchedAt: time.Now()})
	return profile.DisplayName
}

// --- Policy checks ---

// allowed applies dm_policy or group_policy. An unpaired group gets the pairing
// prompt only for messages addressed to the bot, so ordinary chatter in an
// unapproved group does not trigger it.
func (c *Channel) allowed(ctx context.Context, userID, chatID string, isDM, addressed bool) bool {
	pairingID := userID
	var result channels.PolicyResult
	if isDM {
		result = c.CheckDMPolicy(ctx, userID, c.cfg.DMPolicy)
	} else {
		pairingID = "group:" + chatID
		// The allowlist accepts either the sender or the whole group.
		if c.cfg.GroupPolicy == "allowlist" {
			return c.HasAllowList() && (c.IsAllowed(userID) || c.IsAllowed(chatID))
		}
		result = c.CheckGroupPolicy(ctx, userID, chatID, c.cfg.GroupPolicy)
	}
	if result == channels.PolicyNeedsPairing && addressed {
		c.sendPairingReply(ctx, pairingID, chatID)
	}
	return result == channels.PolicyAllow
}

func (c *Channel) sendPairingReply(ctx context.Context, pairingID, chatID string) {
	ps := c.PairingService()
	if ps == nil || !c.CanSendPairingNotif(pairingID, pairingDebounceTime) {
		return
	}
	code, err := ps.RequestPairing(ctx, pairingID, c.Name(), chatID, "default", nil)
	if err != nil {
		slog.Warn("line: failed to request pairing code", "channel", c.Name(), "error", err)
		return
	}

	key, vars := systemmessages.KeyPairingAccountRequired, systemmessages.Vars{
		"platform":  "LINE",
		"sender_id": pairingID,
		"code":      code,
	}
	if strings.HasPrefix(pairingID, "group:") {
		key, vars = systemmessages.KeyPairingGroupPrivateRequired, systemmessages.Vars{"platform": "LINE", "code": code}
	}
	if err := c.deliver(ctx, chatID, textMessages(c.SystemMessage("", key, vars))); err != nil {
		slog.Warn("line: failed to send pairing reply", "channel", c.Name(), "error", err)
		return
	}
	c.MarkPairingNotifSent(pairingID)
}
