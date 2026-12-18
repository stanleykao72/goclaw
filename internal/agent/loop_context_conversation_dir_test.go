package agent

import (
	"context"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// The directory files may be sent from comes out of the real context wiring.
func TestInjectContext_ConversationDir(t *testing.T) {
	for name, req := range map[string]*RunRequest{
		"group":  {SessionKey: "agent:worker:lineworks:group:chat-1", UserID: "group:lineworks:chat-1", Channel: "lineworks", ChatID: "chat-1", PeerKind: "group"},
		"direct": {SessionKey: "agent:worker:lineworks:direct:user-1", UserID: "user-1", Channel: "lineworks", ChatID: "user-1", PeerKind: "direct"},
	} {
		setup, err := newArtifactTestLoop(t.TempDir()).injectContext(context.Background(), req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if ws, got := tools.ToolWorkspaceFromCtx(setup.ctx), tools.ConversationDir(setup.ctx); got == "" || got != ws {
			t.Errorf("%s: conversation dir %q, workspace %q", name, got, ws)
		}
	}
}
