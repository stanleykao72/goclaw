package gateway

import (
	"context"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// Tools reached over the MCP bridge must see the same conversation directory.
func TestBridgeIdentityKeepsConversationDir(t *testing.T) {
	ws := t.TempDir() + "/group_lineworks_chat-1"
	ctx := injectBridgeIdentity(context.Background(), ResolvedIdentity{
		UserID: "group:lineworks:chat-1", Channel: "lineworks", ChatID: "chat-1", PeerKind: "group",
		Workspace: ws, SessionKey: "agent:worker:lineworks:group:chat-1",
	}, nil)
	if got := tools.ConversationDir(ctx); got != ws {
		t.Errorf("conversation dir %q, want %q", got, ws)
	}
}
