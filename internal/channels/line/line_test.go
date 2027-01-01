package line

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/config"
)

// apiCall is one request the fake LINE API received.
type apiCall struct {
	path string
	body struct {
		To         string           `json:"to"`
		ReplyToken string           `json:"replyToken"`
		ChatID     string           `json:"chatId"`
		Messages   []map[string]any `json:"messages"`
	}
}

// fakeLINE is a minimal Messaging API server.
type fakeLINE struct {
	*httptest.Server
	mu      sync.Mutex
	calls   []apiCall
	status  map[string]int // path → forced HTTP status
	content []byte         // body of message content downloads
}

func newFakeLINE(t *testing.T) *fakeLINE {
	t.Helper()
	f := &fakeLINE{status: map[string]int{}, content: []byte("binary")}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := apiCall{path: r.URL.Path}
		_ = json.NewDecoder(r.Body).Decode(&call.body)
		f.mu.Lock()
		f.calls = append(f.calls, call)
		status := f.status[r.URL.Path]
		f.mu.Unlock()

		if status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"forced"}`)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/content"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(f.content)
		case strings.Contains(r.URL.Path, "/profile/"), strings.Contains(r.URL.Path, "/member/"):
			_, _ = io.WriteString(w, `{"displayName":"Mei"}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeLINE) fail(path string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[path] = status
}

func (f *fakeLINE) callsTo(path string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.path == path {
			out = append(out, c)
		}
	}
	return out
}

const (
	pathReply   = "/v2/bot/message/reply"
	pathPush    = "/v2/bot/message/push"
	pathBotInfo = "/v2/bot/info"
)

func openConfig(secret string) config.LineConfig {
	return config.LineConfig{
		ChannelAccessToken: "token", ChannelSecret: secret,
		DMPolicy: "open", GroupPolicy: "open",
	}
}

// startChannel starts a channel against the fake API and stops it after the test.
func startChannel(t *testing.T, f *fakeLINE, cfg config.LineConfig, mediaURL MediaURLFunc) (*Channel, *bus.MessageBus) {
	t.Helper()
	msgBus := bus.New()
	ch, err := newChannel(cfg, msgBus, nil, nil, mediaURL, f.URL, f.URL)
	if err != nil {
		t.Fatalf("newChannel: %v", err)
	}
	if err := ch.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = ch.Stop(context.Background()) })
	return ch, msgBus
}

func sign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func deliverWebhook(secret, body string) int {
	req := httptest.NewRequest(http.MethodPost, webhookPath, strings.NewReader(body))
	req.Header.Set("X-Line-Signature", sign(secret, body))
	rec := httptest.NewRecorder()
	globalRouter.ServeHTTP(rec, req)
	return rec.Code
}

func textEvent(id, source, text, mention string) string {
	if mention != "" {
		mention = `,"mention":{"mentionees":[` + mention + `]}`
	}
	return fmt.Sprintf(`{"events":[{"type":"message","mode":"active","webhookEventId":%q,"replyToken":"rt-%s",
		"timestamp":1767225600000,"source":%s,"message":{"type":"text","id":"m-%s","text":%q%s}}]}`, id, id, source, id, text, mention)
}

const (
	dmSource    = `{"type":"user","userId":"U1"}`
	groupSource = `{"type":"group","userId":"U1","groupId":"G1"}`
)

// inbound returns the next message on the bus, or ok=false after wait.
func inbound(t *testing.T, b *bus.MessageBus, wait time.Duration) (bus.InboundMessage, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	return b.ConsumeInbound(ctx)
}

func mustInbound(t *testing.T, b *bus.MessageBus) bus.InboundMessage {
	t.Helper()
	msg, ok := inbound(t, b, 3*time.Second)
	if !ok {
		t.Fatal("no message reached the bus")
	}
	return msg
}

// --- Webhook route and signatures ---

// Two instances must not mount the route twice: http.ServeMux panics on a
// duplicate pattern, which used to crash the gateway at startup.
func TestWebhookHandler_TwoInstancesMountOnce(t *testing.T) {
	old := globalRouter
	globalRouter = &webhookRouter{instances: map[string]*Channel{}}
	t.Cleanup(func() { globalRouter = old })

	mgr := channels.NewManager(bus.New())
	for _, name := range []string{"line-a", "line-b"} {
		ch, err := New(openConfig(name), bus.New(), nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		mgr.RegisterChannel(name, ch)
	}

	mux := http.NewServeMux()
	routes := mgr.WebhookHandlers()
	for _, r := range routes {
		mux.Handle(r.Path, r.Handler)
	}
	if len(routes) != 1 || routes[0].Path != webhookPath {
		t.Fatalf("routes = %+v, want exactly %s", routes, webhookPath)
	}
}

func TestWebhook_RejectsBadSignature(t *testing.T) {
	f := newFakeLINE(t)
	_, b := startChannel(t, f, openConfig("s-bad"), nil)

	if code := deliverWebhook("wrong-secret", textEvent("e1", dmSource, "hi", "")); code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", code)
	}
	if msg, ok := inbound(t, b, 100*time.Millisecond); ok {
		t.Errorf("unsigned delivery reached the agent: %+v", msg)
	}
}

func TestWebhook_RejectsGetAndOversizedBody(t *testing.T) {
	rec := httptest.NewRecorder()
	globalRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, webhookPath, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", rec.Code)
	}
	if code := deliverWebhook("s", strings.Repeat("x", maxBodyBytes+1)); code != http.StatusBadRequest {
		t.Errorf("oversized status = %d, want 400", code)
	}
}

// The LINE console's Verify button sends a signed body without events.
func TestWebhook_AcceptsVerifyRequest(t *testing.T) {
	f := newFakeLINE(t)
	startChannel(t, f, openConfig("s-verify"), nil)
	if code := deliverWebhook("s-verify", `{"destination":"U0","events":[]}`); code != http.StatusOK {
		t.Errorf("status = %d, want 200", code)
	}
}

func TestWebhook_RoutesToInstanceThatSigned(t *testing.T) {
	f := newFakeLINE(t)
	_, busA := startChannel(t, f, openConfig("s-route-a"), nil)
	_, busB := startChannel(t, f, openConfig("s-route-b"), nil)

	if code := deliverWebhook("s-route-b", textEvent("e1", dmSource, "for b", "")); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if msg := mustInbound(t, busB); msg.Content != "for b" {
		t.Errorf("B got %q", msg.Content)
	}
	if msg, ok := inbound(t, busA, 100*time.Millisecond); ok {
		t.Errorf("A got B's message: %+v", msg)
	}
}

func TestStart_SameLINEChannelTwiceFails(t *testing.T) {
	f := newFakeLINE(t)
	first, _ := startChannel(t, f, openConfig("s-dup"), nil)

	second, err := newChannel(openConfig("s-dup"), bus.New(), nil, nil, nil, f.URL, f.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Start(t.Context()); err == nil {
		t.Fatal("second instance with the same secret must not start")
	}
	// A failed Start leaves the first one reachable, and its Stop is harmless.
	if err := second.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code := deliverWebhook("s-dup", `{"events":[]}`); code != http.StatusOK {
		t.Errorf("first instance lost the webhook: status %d", code)
	}
	// Once the first is stopped (channel reload), the second can take over.
	if err := first.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := second.Start(t.Context()); err != nil {
		t.Fatalf("restart after reload: %v", err)
	}
	_ = second.Stop(t.Context())
}

func TestStart_RejectedTokenIsAuthFailure(t *testing.T) {
	f := newFakeLINE(t)
	f.fail(pathBotInfo, http.StatusUnauthorized)
	ch, err := newChannel(openConfig("s-auth"), bus.New(), nil, nil, nil, f.URL, f.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.Start(t.Context()); err == nil {
		t.Fatal("Start must fail")
	}
	if h := ch.HealthSnapshot(); h.FailureKind != channels.ChannelFailureKindAuth || h.Retryable {
		t.Errorf("health = %+v, want non-retryable auth failure", h)
	}
}

// --- Events ---

func TestHandleEvent_DirectMessage(t *testing.T) {
	f := newFakeLINE(t)
	_, b := startChannel(t, f, openConfig("s-dm"), nil)

	body := textEvent("e1", dmSource, "hello", "")
	deliverWebhook("s-dm", body)
	msg := mustInbound(t, b)
	if msg.SenderID != "U1" || msg.ChatID != "U1" || msg.PeerKind != "direct" || msg.Content != "hello" {
		t.Errorf("message = %+v", msg)
	}
	if msg.Metadata["display_name"] != "Mei" {
		t.Errorf("display_name = %q", msg.Metadata["display_name"])
	}

	deliverWebhook("s-dm", body) // redelivery
	if msg, ok := inbound(t, b, 100*time.Millisecond); ok {
		t.Errorf("redelivered event handled twice: %+v", msg)
	}
}

func TestHandleEvent_GroupNeedsMention(t *testing.T) {
	f := newFakeLINE(t)
	_, b := startChannel(t, f, openConfig("s-group"), nil)

	deliverWebhook("s-group", textEvent("e1", groupSource, "lunch at noon", ""))
	deliverWebhook("s-group", textEvent("e2", groupSource, "@Ken when?", `{"index":0,"length":4,"type":"user","userId":"U2","isSelf":false}`))
	if msg, ok := inbound(t, b, 200*time.Millisecond); ok {
		t.Fatalf("message without a bot mention triggered the agent: %+v", msg)
	}

	// The emoji counts as two UTF-16 units, as in LINE's mention positions.
	deliverWebhook("s-group", textEvent("e3", groupSource, "🍎 @Bot where?", `{"index":3,"length":4,"type":"user","userId":"U0","isSelf":true}`))
	msg := mustInbound(t, b)
	if msg.ChatID != "G1" || msg.PeerKind != "group" {
		t.Errorf("chat = %s (%s), want G1 (group)", msg.ChatID, msg.PeerKind)
	}
	if strings.Contains(msg.Content, "@Bot") || !strings.Contains(msg.Content, "🍎") || !strings.Contains(msg.Content, "where?") {
		t.Errorf("mention not stripped cleanly: %q", msg.Content)
	}
	if !strings.Contains(msg.Content, "lunch at noon") || !strings.Contains(msg.Content, "[From: Mei]") {
		t.Errorf("group context missing: %q", msg.Content)
	}
	if n := len(f.callsTo(loadingPath)); n != 0 {
		t.Errorf("loading animation sent %d times to a group; LINE allows it in 1:1 chats only", n)
	}
}

func TestHandleEvent_PolicyAppliesToPostback(t *testing.T) {
	f := newFakeLINE(t)
	cfg := openConfig("s-postback")
	cfg.DMPolicy = "disabled"
	ch, err := newChannel(cfg, bus.New(), nil, nil, nil, f.URL, f.URL)
	if err != nil {
		t.Fatal(err)
	}
	hook := &recordingHook{}
	ch.RegisterHook(hook)
	if err := ch.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	postback := `{"events":[{"type":"postback","mode":"active","webhookEventId":"%s","replyToken":"r","source":%s,"postback":{"data":"a=1"}}]}`
	deliverWebhook("s-postback", fmt.Sprintf(postback, "e1", groupSource))
	deliverWebhook("s-postback", fmt.Sprintf(postback, "e2", dmSource))
	if !waitFor(func() bool { return atomic.LoadInt32(&hook.pbHits) == 1 }) {
		t.Fatal("allowed postback did not reach the hook")
	}
	_ = ch.Stop(t.Context()) // waits for in-flight work
	if n := atomic.LoadInt32(&hook.pbHits); n != 1 {
		t.Errorf("hook got %d postbacks, want only the one the policy allows", n)
	}
}

func TestHandleEvent_ImageIsDownloaded(t *testing.T) {
	f := newFakeLINE(t)
	_, b := startChannel(t, f, openConfig("s-image"), nil)
	deliverWebhook("s-image", `{"events":[{"type":"message","mode":"active","webhookEventId":"e1","replyToken":"r","source":`+dmSource+`,
		"message":{"type":"image","id":"m1","contentProvider":{"type":"line"}}}]}`)

	msg := mustInbound(t, b)
	if len(msg.Media) != 1 || msg.Media[0].MimeType != "image/png" || filepath.Ext(msg.Media[0].Path) != ".png" {
		t.Fatalf("media = %+v", msg.Media)
	}
	t.Cleanup(func() { _ = os.Remove(msg.Media[0].Path) })
	if data, err := os.ReadFile(msg.Media[0].Path); err != nil || string(data) != "binary" {
		t.Errorf("file = %q, %v", data, err)
	}
}

func TestFetchContent_OversizedFileIsRemoved(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	f := newFakeLINE(t)
	f.content = make([]byte, mediaMaxBytes+1)
	ch, _ := startChannel(t, f, openConfig("s-big"), nil)
	if _, err := ch.fetchContent(t.Context(), "m1", "image"); err == nil {
		t.Fatal("oversized content must be refused")
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "line-*")); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

// --- Sending ---

func TestSend_ReplyTokenThenPush(t *testing.T) {
	f := newFakeLINE(t)
	ch, _ := startChannel(t, f, openConfig("s-send"), nil)
	ch.storeReplyToken("U1", "rt")

	var parts []string
	for i := range 7 {
		parts = append(parts, fmt.Sprintf("%d%s", i, strings.Repeat("中", maxTextUnits-1)))
	}
	if err := ch.Send(t.Context(), bus.OutboundMessage{ChatID: "U1", Content: strings.Join(parts, "")}); err != nil {
		t.Fatal(err)
	}
	replies, pushes := f.callsTo(pathReply), f.callsTo(pathPush)
	if len(replies) != 1 || replies[0].body.ReplyToken != "rt" || len(replies[0].body.Messages) != 5 {
		t.Fatalf("replies = %+v", replies)
	}
	if len(pushes) != 1 || pushes[0].body.To != "U1" || len(pushes[0].body.Messages) != 2 {
		t.Fatalf("pushes = %+v", pushes)
	}
	var got []string
	for _, m := range append(replies[0].body.Messages, pushes[0].body.Messages...) {
		got = append(got, m["text"].(string))
	}
	if strings.Join(got, "") != strings.Join(parts, "") {
		t.Error("text was lost or reordered")
	}

	// The token is single-use.
	if err := ch.Send(t.Context(), bus.OutboundMessage{ChatID: "U1", Content: "again"}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.callsTo(pathReply)); n != 1 {
		t.Errorf("reply token used %d times", n)
	}
}

func TestSend_RejectedReplyFallsBackToPush(t *testing.T) {
	f := newFakeLINE(t)
	f.fail(pathReply, http.StatusBadRequest)
	ch, _ := startChannel(t, f, openConfig("s-fallback"), nil)
	ch.storeReplyToken("U1", "stale")
	if err := ch.Send(t.Context(), bus.OutboundMessage{ChatID: "U1", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.callsTo(pathPush)); n != 1 {
		t.Errorf("pushes = %d, want 1", n)
	}
}

func TestSend_EmptyMessageSendsNothing(t *testing.T) {
	f := newFakeLINE(t)
	ch, _ := startChannel(t, f, openConfig("s-empty"), nil)
	if err := ch.Send(t.Context(), bus.OutboundMessage{ChatID: "U1"}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.callsTo(pathPush)); n != 0 {
		t.Errorf("pushes = %d, want 0", n)
	}
}

func TestSend_Media(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, size int) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	small, large, doc := write("chart.png", 10), write("photo.jpg", maxPreviewBytes+1), write("report.pdf", 10)
	publish := func(p string) (string, bool) { return "https://gw.example.com/f/" + filepath.Base(p), true }

	tests := []struct {
		name     string
		url      string
		publish  MediaURLFunc
		wantType string
		wantIn   string
		wantErr  bool
	}{
		{"local image is published", small, publish, "image", "https://gw.example.com/f/chart.png", false},
		{"image over the preview limit becomes a link", large, publish, "text", "https://gw.example.com/f/photo.jpg", false},
		{"document becomes a link", doc, publish, "text", "https://gw.example.com/f/report.pdf", false},
		{"remote https image", "https://cdn.example.com/a/x.png?v=1", nil, "image", "https://cdn.example.com/a/x.png?v=1", false},
		{"plain http image becomes a link", "http://cdn.example.com/x.png", nil, "text", "http://cdn.example.com/x.png", false},
		{"local file without a public URL", small, nil, "", "", true},
		{"refused by the publisher", small, func(string) (string, bool) { return "", false }, "", "", true},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeLINE(t)
			ch, _ := startChannel(t, f, openConfig(fmt.Sprintf("s-media-%d", i)), tc.publish)
			err := ch.Send(t.Context(), bus.OutboundMessage{
				ChatID: "U1", Content: "here", Media: []bus.MediaAttachment{{URL: tc.url}},
			})
			if got := errors.Is(err, channels.ErrMediaUnsupported); got != tc.wantErr {
				t.Fatalf("err = %v, want unsupported-media error: %t", err, tc.wantErr)
			}
			pushes := f.callsTo(pathPush)
			if len(pushes) != 1 {
				t.Fatalf("pushes = %d, want 1", len(pushes))
			}
			msgs := pushes[0].body.Messages
			if msgs[0]["text"] != "here" {
				t.Errorf("the text must arrive even when the file cannot: %v", msgs[0])
			}
			if tc.wantErr {
				if len(msgs) != 1 {
					t.Errorf("messages = %v, want the text only", msgs)
				}
				return
			}
			raw, _ := json.Marshal(msgs[1])
			if msgs[1]["type"] != tc.wantType || !strings.Contains(string(raw), tc.wantIn) {
				t.Errorf("message = %s, want %s with %s", raw, tc.wantType, tc.wantIn)
			}
		})
	}
}

func TestSend_QuotaErrorDegradesThenRecovers(t *testing.T) {
	f := newFakeLINE(t)
	ch, _ := startChannel(t, f, openConfig("s-quota"), nil)
	f.fail(pathPush, http.StatusTooManyRequests)
	if err := ch.Send(t.Context(), bus.OutboundMessage{ChatID: "U1", Content: "hi"}); err == nil {
		t.Fatal("want an error")
	}
	if s := ch.HealthSnapshot().State; s != channels.ChannelHealthStateDegraded {
		t.Errorf("state = %s, want degraded", s)
	}
	f.fail(pathPush, 0)
	if err := ch.Send(t.Context(), bus.OutboundMessage{ChatID: "U1", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	if s := ch.HealthSnapshot().State; s != channels.ChannelHealthStateHealthy {
		t.Errorf("state = %s, want healthy", s)
	}
}

func TestSweep_DropsUnusedReplyTokens(t *testing.T) {
	ch := &Channel{}
	ch.replyTokens.Store("old", replyTokenEntry{token: "a", receivedAt: time.Now().Add(-2 * replyTokenTTL)})
	ch.storeReplyToken("new", "b")
	ch.sweep(time.Now())
	if _, ok := ch.replyTokens.Load("old"); ok {
		t.Error("expired token kept")
	}
	if token, ok := ch.takeReplyToken("new"); !ok || token != "b" {
		t.Error("fresh token lost")
	}
}

// --- Text ---

func TestSplitMessage(t *testing.T) {
	units := func(s string) int { return len(utf16.Encode([]rune(s))) }
	tests := []struct {
		name string
		text string
		max  int
		want []string
	}{
		{"fits", "abc", 3, []string{"abc"}},
		{"three-byte runes count once", "中文字元", 4, []string{"中文字元"}},
		{"never cuts a rune", "中文字元", 3, []string{"中文字", "元"}},
		{"emoji count twice", "🍎🍎🍎", 4, []string{"🍎🍎", "🍎"}},
		{"odd limit before an emoji", "a🍎b", 2, []string{"a", "🍎", "b"}},
		{"prefers a line break", "ab\ncdef", 5, []string{"ab", "cdef"}},
		{"no blank chunks", "ab\n\n\n\n\n\ncd", 4, []string{"ab", "cd"}},
		{"empty", "", 5, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := splitMessage(tc.text, tc.max)
			if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			for _, p := range got {
				if !utf8.ValidString(p) || units(p) > tc.max {
					t.Errorf("chunk %q is invalid or over the limit", p)
				}
			}
		})
	}
}

func TestFormatForLINE(t *testing.T) {
	tests := []struct{ in, want string }{
		{"**bold** and **two words**", "bold and two words"},
		{"**重點**：明天", "重點：明天"},
		{"run `rm **/*.tmp` now", "run `rm **/*.tmp` now"},
		{"```py\nx = 2**3**2\n```", "```py\nx = 2**3**2\n```"},
		{"2 ** 3 ** 2", "2 ** 3 ** 2"},
		{"* item\n* other", "* item\n* other"},
	}
	for _, tc := range tests {
		if got := formatForLINE(tc.in); got != tc.want {
			t.Errorf("formatForLINE(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestStripSelfMentions_IgnoresBadSpans(t *testing.T) {
	for _, m := range []mentionSpan{{Index: -1, Length: 2}, {Index: 0, Length: 99}, {Index: 1, Length: 2}, {Index: 0, Length: 0}} {
		if got := stripSelfMentions("hello", []mentionSpan{m}); got != "hello" {
			t.Errorf("%+v changed the text to %q", m, got)
		}
	}
}

// --- Factory ---

func TestFactory(t *testing.T) {
	factory := FactoryWithPendingStore(nil, nil)
	if _, err := factory("x", json.RawMessage(`{"channel_secret":"s"}`), nil, bus.New(), nil); err == nil {
		t.Error("missing access token must be refused")
	}
	ch, err := factory("support", json.RawMessage(`{"channel_access_token":"t","channel_secret":"s"}`),
		json.RawMessage(`{"history_limit":0,"require_mention":false}`), bus.New(), nil)
	if err != nil {
		t.Fatal(err)
	}
	line := ch.(*Channel)
	if line.Name() != "support" || line.cfg.GroupPolicy != "pairing" || line.HistoryLimit() != 0 || line.RequireMention() {
		t.Errorf("name=%s group_policy=%s history=%d mention=%t", line.Name(), line.cfg.GroupPolicy, line.HistoryLimit(), line.RequireMention())
	}
}
