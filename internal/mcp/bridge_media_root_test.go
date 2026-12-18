package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// Media forwarded from a bridge tool carries the conversation directory, and no
// sender: the bridge keeps the one its process was started with.
func TestForwardedMediaCarriesConversationDir(t *testing.T) {
	ws := t.TempDir() + "/u1"
	ctx := tools.WithToolWorkspace(context.Background(), ws)
	ctx = store.WithUserID(ctx, "u1")
	ctx = store.WithSenderID(ctx, "lineworks:asker")
	ctx = tools.WithToolSessionKey(ctx, "agent:a:lw:direct:chat-1")
	ctx = tools.WithToolChannel(ctx, "lw")
	ctx = tools.WithToolChatID(ctx, "chat-1")
	mb := bus.New()
	defer mb.Close()
	forwardMediaToOutbound(ctx, mb, "write_file", &tools.Result{Media: []bus.MediaFile{{Path: ws + "/a.txt"}}})
	wait, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	msg, ok := mb.SubscribeOutbound(wait)
	if !ok || len(msg.Media) != 1 || msg.Media[0].Root != ws || msg.Metadata["lw_asker"] != "" {
		t.Errorf("ok=%v message=%+v", ok, msg)
	}
}
