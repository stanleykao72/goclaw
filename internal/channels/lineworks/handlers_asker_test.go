package lineworks

import (
	"context"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
)

// A dispatched question names its asker on the way to the agent, and the reply
// still has it; it also starts that asker's file count afresh.
func TestInboundMessageBindsTheAsker(t *testing.T) {
	mb := bus.New()
	defer mb.Close()
	c := New(&recordClient{}, Config{}, mb)
	c.requestState("g1", "user-1").count = maxRequestFiles
	var ev callbackEvent
	ev.Source.UserID, ev.Source.ChannelID = "user-1", "g1"
	ev.Content.Type, ev.Content.Text = contentTypeText, "問"
	c.handleMessageEvent(ev)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	in, ok := mb.ConsumeInbound(ctx)
	if !ok || channels.CopyFinalRoutingMeta(in.Metadata)[metaAsker] != "user-1" {
		t.Fatalf("ok=%v meta=%v", ok, in.Metadata)
	}
	if v, _ := c.lastAsker.Load("g1"); v != "user-1" {
		t.Errorf("last asker %v", v)
	}
	if n := c.requestState("g1", "user-1").count; n != 0 {
		t.Errorf("count %d", n)
	}
}
