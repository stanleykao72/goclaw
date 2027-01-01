package line

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/line/line-bot-sdk-go/v7/linebot"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/channels/media"
)

// maxPreviewBytes is LINE's limit for the preview of an image message. The
// original is used as its own preview, so larger images go out as a link.
const maxPreviewBytes = 1 << 20

// Send delivers an outbound message: text first, then one message per
// attachment. Attachments LINE cannot fetch do not hold back the rest; they
// are reported in the returned error.
func (c *Channel) Send(ctx context.Context, msg bus.OutboundMessage) error {
	if !c.IsRunning() {
		return errors.New("line channel is not running")
	}
	if msg.ChatID == "" {
		return errors.New("line: chat_id is required for outbound message")
	}

	messages := textMessages(formatForLINE(msg.Content))
	var mediaErr error
	for _, att := range msg.Media {
		messages = append(messages, textMessages(formatForLINE(att.Caption))...)
		m, err := c.mediaMessage(att)
		if err != nil {
			mediaErr = errors.Join(mediaErr, err)
			continue
		}
		messages = append(messages, m)
	}
	return errors.Join(c.deliver(ctx, msg.ChatID, messages), mediaErr)
}

func textMessages(text string) []linebot.SendingMessage {
	var out []linebot.SendingMessage
	for _, chunk := range splitMessage(text, maxTextUnits) {
		out = append(out, linebot.NewTextMessage(chunk))
	}
	return out
}

// mediaMessage builds the LINE message for an attachment. LINE takes media by
// public HTTPS URL only, so a local file is published through mediaURL.
func (c *Channel) mediaMessage(att bus.MediaAttachment) (linebot.SendingMessage, error) {
	link, name, size := att.URL, "", int64(0)
	if u, err := url.Parse(att.URL); err == nil && (u.Scheme == "https" || u.Scheme == "http") {
		name = path.Base(u.Path)
	} else {
		name = filepath.Base(att.URL)
		info, err := os.Stat(att.URL)
		if err != nil {
			return nil, fmt.Errorf("line: attachment %s: %w", name, err)
		}
		size = info.Size()
		published, ok := "", false
		if c.mediaURL != nil {
			published, ok = c.mediaURL(att.URL)
		}
		if !ok {
			return nil, fmt.Errorf("line: attachment %s is a local file with no public URL (set gateway.public_url to an https address; temporary files cannot be sent): %w",
				name, channels.ErrMediaUnsupported)
		}
		link = published
	}

	contentType := att.ContentType
	if contentType == "" {
		contentType = media.DetectMIMEType(name)
	}
	isImage := contentType == "image/jpeg" || contentType == "image/png"
	if isImage && strings.HasPrefix(link, "https://") && size <= maxPreviewBytes {
		return linebot.NewImageMessage(link, link), nil
	}
	// LINE bots cannot send other files, so the user gets a link.
	return linebot.NewTextMessage(name + "\n" + link), nil
}

// deliver sends messages in order. The first batch uses the chat's reply token
// when there is a fresh one, because replies do not count against the monthly
// quota; everything else is pushed.
func (c *Channel) deliver(ctx context.Context, chatID string, messages []linebot.SendingMessage) error {
	if len(messages) == 0 {
		return nil
	}
	if token, ok := c.takeReplyToken(chatID); ok {
		n := min(len(messages), maxMessagesPerCall)
		if _, err := c.bot.ReplyMessage(token, messages[:n]...).WithContext(ctx).Do(); err != nil {
			slog.Warn("line: reply failed, falling back to push", "channel", c.Name(), "error", err)
		} else {
			messages = messages[n:]
		}
	}
	return c.push(ctx, chatID, messages)
}

func (c *Channel) push(ctx context.Context, chatID string, messages []linebot.SendingMessage) error {
	for len(messages) > 0 {
		n := min(len(messages), maxMessagesPerCall)
		if _, err := c.bot.PushMessage(chatID, messages[:n]...).WithContext(ctx).Do(); err != nil {
			c.recordAPIError(err)
			return fmt.Errorf("line push: %w", err)
		}
		messages = messages[n:]
	}
	if c.HealthSnapshot().State == channels.ChannelHealthStateDegraded {
		c.MarkHealthy("")
	}
	return nil
}

// recordAPIError reflects failures that affect the whole channel in its health.
func (c *Channel) recordAPIError(err error) {
	switch apiErrorCode(err) {
	case http.StatusUnauthorized:
		c.MarkFailed("LINE rejected the access token", err.Error(), channels.ChannelFailureKindAuth, false)
	case http.StatusTooManyRequests:
		c.MarkDegraded("LINE rate limit or monthly quota reached", err.Error(), channels.ChannelFailureKindNetwork, true)
	}
}

func (c *Channel) storeReplyToken(chatID, token string) {
	if token != "" {
		c.replyTokens.Store(chatID, replyTokenEntry{token: token, receivedAt: time.Now()})
	}
}

// takeReplyToken removes the chat's reply token and returns it if still valid.
// A token can be used only once.
func (c *Channel) takeReplyToken(chatID string) (string, bool) {
	v, ok := c.replyTokens.LoadAndDelete(chatID)
	if !ok {
		return "", false
	}
	e := v.(replyTokenEntry)
	return e.token, time.Since(e.receivedAt) < replyTokenTTL
}

// SendChunks implements LineSender.
func (c *Channel) SendChunks(chatID string, chunks []string) error {
	var messages []linebot.SendingMessage
	for _, chunk := range chunks {
		messages = append(messages, textMessages(chunk)...)
	}
	return c.deliver(c.runContext(), chatID, messages)
}

// PushFlex implements LineSender.
func (c *Channel) PushFlex(chatID, altText string, flexJSON []byte) error {
	msg, err := flexMessage(altText, flexJSON)
	if err != nil {
		return err
	}
	return c.push(c.runContext(), chatID, []linebot.SendingMessage{msg})
}

// ReplyFlex implements LineSender.
func (c *Channel) ReplyFlex(chatID, altText string, flexJSON []byte) error {
	msg, err := flexMessage(altText, flexJSON)
	if err != nil {
		return err
	}
	return c.deliver(c.runContext(), chatID, []linebot.SendingMessage{msg})
}

func flexMessage(altText string, flexJSON []byte) (linebot.SendingMessage, error) {
	container, err := linebot.UnmarshalFlexMessageJSON(flexJSON)
	if err != nil {
		return nil, fmt.Errorf("line: decode flex message: %w", err)
	}
	return linebot.NewFlexMessage(altText, container), nil
}

// showLoading displays LINE's loading animation until the reply arrives.
// Best-effort. LINE supports it in one-on-one chats only.
func (c *Channel) showLoading(ctx context.Context, userID string) {
	body, err := json.Marshal(map[string]any{"chatId": userID, "loadingSeconds": loadingSeconds})
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+loadingPath, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.cfg.ChannelAccessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		slog.Debug("line: loading animation failed", "channel", c.Name(), "error", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		slog.Debug("line: loading animation refused", "channel", c.Name(), "status", resp.StatusCode, "body", string(detail))
	}
}
