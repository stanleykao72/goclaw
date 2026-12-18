package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// However the reference is written, a forward takes no file out of the chat.
func TestForwardNeverCarriesAFile(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "u1")
	os.MkdirAll(ws, 0o755)
	p := filepath.Join(ws, "a.txt")
	os.WriteFile(p, []byte("x"), 0o600)
	for _, message := range []string{"MEDIA:" + p, "MEDIA: " + p, "  MEDIA:  " + p, "看\nMEDIA:" + p} {
		mb := bus.New()
		tool := NewMessageTool(ws, true)
		tool.SetMessageBus(mb)
		ctx := WithToolWorkspace(context.Background(), ws)
		ctx = store.WithUserID(ctx, "u1")
		ctx = WithToolChannel(ctx, "lw")
		ctx = WithToolChannelType(ctx, "lineworks")
		ctx = WithToolChatID(ctx, "chat-1")
		ctx = WithToolSessionKey(ctx, "agent:a:lw:direct:chat-1")
		res := tool.Execute(ctx, map[string]any{"action": "send", "channel": "other", "target": "chat-2",
			"message": message, "forward": true, "forward_reason": "asked"})
		if !res.IsError || !strings.Contains(res.ForLLM, "current conversation") {
			t.Errorf("%q: %s", message, res.ForLLM)
		}
		wait, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		if msg, ok := mb.SubscribeOutbound(wait); ok {
			t.Errorf("%q published %+v", message, msg)
		}
		cancel()
		mb.Close()
	}
}
