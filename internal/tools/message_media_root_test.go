package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// A MEDIA: reference inside a longer message carries the conversation directory.
func TestEmbeddedMediaCarriesConversationDir(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "u1")
	os.MkdirAll(ws, 0o755)
	p := filepath.Join(ws, "a.txt")
	os.WriteFile(p, []byte("x"), 0o600)
	mb := bus.New()
	defer mb.Close()
	tool := NewMessageTool(ws, true)
	tool.SetMessageBus(mb)
	ctx := WithToolWorkspace(context.Background(), ws)
	ctx = store.WithUserID(ctx, "u1")
	ctx = WithToolChannel(ctx, "lw")
	ctx = WithToolChatID(ctx, "chat-1")
	ctx = WithToolSessionKey(ctx, "agent:a:lw:direct:chat-1")
	if res := tool.Execute(ctx, map[string]any{"action": "send", "message": "給你\nMEDIA:" + p}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	wait, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	msg, ok := mb.SubscribeOutbound(wait)
	if !ok || len(msg.Media) != 1 || msg.Media[0].Root != ws {
		t.Errorf("ok=%v message=%+v", ok, msg)
	}
}
