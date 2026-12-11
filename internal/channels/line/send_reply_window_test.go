package line

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/line/line-bot-sdk-go/v7/linebot"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
)

// Spec gateway-native-reply-delivery > "LINE official account reply stays
// within the reply window": a long native-loop turn must still deliver (push
// when the reply token expired or was consumed by an earlier message of the
// same turn). Behaviour is unchanged by the switch; this pins it.

type lineAPIRecorder struct {
	mu    sync.Mutex
	paths []string
}

func newLineTestChannel(t *testing.T) (*Channel, *lineAPIRecorder) {
	t.Helper()
	rec := &lineAPIRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.paths = append(rec.paths, r.URL.Path)
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	bot, err := linebot.New("test-secret-not-real", "test-token-not-real", linebot.WithEndpointBase(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	return &Channel{bot: bot}, rec
}

func (r *lineAPIRecorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...)
}

func TestLineSendPushesWhenReplyTokenExpired(t *testing.T) {
	c, rec := newLineTestChannel(t)
	c.replyTokens.Store("U1", replyTokenEntry{token: "tok", receivedAt: time.Now().Add(-2 * time.Minute)})
	if err := c.Send(context.Background(), bus.OutboundMessage{ChatID: "U1", Content: "final answer"}); err != nil {
		t.Fatal(err)
	}
	if got := rec.seen(); len(got) != 1 || got[0] != "/v2/bot/message/push" {
		t.Fatalf("API calls = %v, want one push after the reply window", got)
	}
}

func TestLineSendUsesReplyOnceThenPushes(t *testing.T) {
	c, rec := newLineTestChannel(t)
	c.replyTokens.Store("U1", replyTokenEntry{token: "tok", receivedAt: time.Now()})
	for _, content := range []string{"first", "second"} {
		if err := c.Send(context.Background(), bus.OutboundMessage{ChatID: "U1", Content: content}); err != nil {
			t.Fatal(err)
		}
	}
	got := rec.seen()
	if len(got) != 2 || got[0] != "/v2/bot/message/reply" || got[1] != "/v2/bot/message/push" {
		t.Fatalf("API calls = %v, want reply then push (token consumed by the first message)", got)
	}
}
