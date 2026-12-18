package lineworks

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	lw "github.com/nextlevelbuilder/goclaw/internal/lineworks"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
)

// maxSendChunks bounds how many chunks a single outbound delivery will send,
// so a pathologically long agent response cannot spam a chat.
const maxSendChunks = 5

// botClient is the outbound surface the channel needs to deliver messages. The
// factory's clientAdapter bridges the SDK's *lineworks.Client to it (the SDK
// already exposes the two per-endpoint send methods; the adapter only adds
// InvalidateToken). Keeping it as a local interface decouples the channel from
// the concrete SDK type and makes the send paths unit-testable with a fake.
//
// Routing follows the Bot send API: a 1:1 reply goes to the user
// (POST /bots/{botId}/users/{userId}/messages) via SendTextToUser; a group/room
// reply goes to the channel (POST /bots/{botId}/channels/{channelId}/messages)
// via SendTextToChannel.
//
// InvalidateToken drops the cached access token so the next call re-mints one
// via the JWT-bearer flow — used by the auth-error retry below.
type botClient interface {
	SendTextToUser(ctx context.Context, userID, text string) error
	SendTextToChannel(ctx context.Context, channelID, text string) error
	InvalidateToken()
}

// Send delivers an outbound message to a LINE WORKS chat. It satisfies the
// channels.Channel Send contract (called by the bus dispatcher).
//
// The peer is recovered from msg.Metadata, populated on the inbound side by
// handleMessageEvent: metaPeerKind distinguishes group vs direct, and
// metaUserID / metaChannelID carry the resource ids. When metadata is absent
// (e.g. a plugin-initiated push that built the OutboundMessage from scratch),
// we fall back to treating msg.ChatID as a 1:1 userId — the common
// workflow-plugin case where 待辦/日報 replies go back to the requesting user.
func (c *Channel) Send(ctx context.Context, msg bus.OutboundMessage) error {
	// The agent reply has arrived — cancel any pending "processing" ack for this
	// chat (the ack itself is sent via SendText, not Send, so it never self-
	// cancels here).
	c.ackPending.Delete(msg.ChatID)

	userID, channelID := c.routePeer(msg.ChatID, msg.Metadata)

	var links []string // web addresses, and captions of local files
	var files []bus.MediaAttachment
	var roots []string
	mentioned := msg.MentionedFiles
	for _, m := range msg.Media {
		mentioned = append(mentioned, mediaRefs(m.Caption, m.Root)...)
		if isRemote(m.URL) {
			links = append(links, strings.TrimPrefix(m.Caption+"\n"+m.URL, "\n"))
			continue
		}
		if m.Root != "" {
			roots = append(roots, m.Root)
		}
		if m.Caption != "" {
			links = append(links, hideHostPaths(m.Caption, roots))
		}
		files = append(files, m)
	}

	var root string
	if len(roots) > 0 {
		root = roots[0]
	}
	mentioned = append(mentioned, mediaRefs(msg.Content, root)...)
	content := hideHostPaths(msg.Content, roots)
	text := markdownToPlainText(content)
	if strings.TrimSpace(text) == "" {
		// Conversion must never turn a reply into silence.
		text = strings.TrimSpace(content)
	}
	if text == "" && len(msg.Media) == 0 {
		return nil
	}

	// The asker is the one whose message this answers, whoever spoke since.
	asker := msg.Metadata[metaAsker]
	if asker == "" {
		if v, ok := c.lastAsker.Load(msg.ChatID); ok {
			asker, _ = v.(string)
		}
	}
	// In a group the first text sent mentions them. A file message cannot
	// mention anyone, so a message of files alone is announced.
	mention := ""
	if channelID != "" && asker != "" {
		mention = "<m userId=\"" + asker + "\"> "
	}
	say := func(line string) error {
		tag := mention
		mention = ""
		return c.post(ctx, userID, channelID, tag, line, roots, nil)
	}
	var announce func()
	if text == "" && mention != "" && len(files) > 0 {
		announce = func() {
			label := "檔案如下："
			if len(files) == 1 {
				label = "檔案：" + displayName(files[0].URL)
			}
			if err := say(label); err != nil {
				slog.Error("LINEWORKS: failed to announce files", "chatID", msg.ChatID, "err", err)
			}
		}
	}

	if text != "" {
		tag := mention
		mention = ""
		if err := c.post(ctx, userID, channelID, tag, text, roots, func(text string) []string {
			chunks, dropped := numberedChunks(text, chunkLength, maxSendChunks)
			if dropped > 0 {
				slog.Warn("LINEWORKS: reply truncated", "chatID", msg.ChatID, "sent", len(chunks), "droppedChars", dropped)
			}
			return chunks
		}); err != nil {
			return err
		}
	}

	// Web addresses go as text; local files are uploaded.
	for _, line := range links {
		if err := say(line); err != nil {
			slog.Error("LINEWORKS: failed to send media line", "chatID", msg.ChatID, "err", err)
		}
	}

	state := c.requestState(msg.ChatID, asker)
	var notices []string
	if len(files) > 0 {
		notices = c.sendFiles(ctx, msg.ChatID, userID, channelID, state, files, say, announce)
	}
	// A file the reply points at that never went out: the user must not think
	// it arrived.
	if len(notices) == 0 && c.unsent(msg.ChatID, mentioned) {
		notices = append(notices, noticeNotSent)
	}
	for _, notice := range notices {
		if say(notice) != nil {
			break
		}
	}

	return nil
}

// post is the one way text leaves the channel. Host paths are hidden here,
// after any conversion that could put one together again and before splitting,
// so that none survives in two halves. Only tag, the channel's own mention, may
// mention anyone. A nil split sends one message.
func (c *Channel) post(ctx context.Context, userID, channelID, tag, text string, roots []string, split func(string) []string) error {
	text = tag + plainText(hideHostPaths(text, roots))
	chunks := []string{text}
	if split != nil {
		chunks = split(text)
	}
	for i, chunk := range chunks {
		// No resend here: a repeat could deliver the same chunk twice.
		if err := c.sendText(ctx, userID, channelID, chunk); err != nil {
			slog.Error("LINEWORKS: chunk not sent, remaining chunks skipped", "chunk", i+1, "total", len(chunks))
			return err
		}
	}
	return nil
}

// sendText sends one text message with a single token-refresh retry. The
// content is routed to the user (1:1) or channel (group) endpoint based on
// whether channelID is set. If the first attempt fails with an auth error
// (expired/invalid/revoked access token), the cached token is invalidated and
// the send is retried exactly once.
func (c *Channel) sendText(ctx context.Context, userID, channelID, text string) error {
	if c.client == nil {
		// Nil client path mirrors line.sendChunks: unit tests that exercise
		// higher-level helpers without a real client get a silent no-op.
		return nil
	}

	send := func() error {
		if channelID != "" {
			return c.client.SendTextToChannel(ctx, channelID, text)
		}
		return c.client.SendTextToUser(ctx, userID, text)
	}

	err := send()
	if err != nil && isAuthError(err) {
		slog.Warn("LINEWORKS: send got auth error, refreshing token and retrying once", "err", err)
		c.client.InvalidateToken()
		err = send()
	}
	if err != nil {
		slog.Error("LINEWORKS: send text failed", "userID", userID, "channelID", channelID, "err", err)
		return err
	}
	return nil
}

// isAuthError reports whether err is a token-expiry / unauthorized error from
// the lineworks client, signalling a single token-refresh retry is worthwhile.
func isAuthError(err error) bool {
	return errors.Is(err, lw.ErrUnauthorized)
}

// routePeer resolves a stored chat key into the (userID, channelID) pair the
// Bot send API expects. Inbound metadata is authoritative; when absent we fall
// back to treating the key as a 1:1 userId.
func (c *Channel) routePeer(chatID string, metadata map[string]string) (userID, channelID string) {
	if metadata != nil {
		if metadata[metaPeerKind] == peerGroup {
			cid := metadata[metaChannelID]
			if cid == "" {
				cid = chatID
			}
			return "", cid
		}
		if uid := metadata[metaUserID]; uid != "" {
			return uid, ""
		}
	}
	// No inbound metadata (the common agent-reply path: the bus delivers an
	// OutboundMessage carrying only ChatID). Fall back to the remembered peer
	// kind so group replies route to the channel endpoint — without this a
	// group chatID is mis-sent to /users/{id} and rejected (HTTP 400).
	if _, ok := c.groupChats.Load(chatID); ok {
		return "", chatID
	}
	return chatID, ""
}
