package tools

import (
	"context"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/store"
)

func TestConversationDir(t *testing.T) {
	for name, tc := range map[string]struct{ ws, user, session, want string }{
		"own directory":    {"/w/hub/room/u1", "u1", "agent:a:room:direct:1", "/w/hub/room/u1"},
		"shared workspace": {"/w/hub/room", "u1", "agent:a:room:direct:1", ""},
		"another user":     {"/w/hub/room/u2", "u1", "agent:a:room:direct:1", ""},
		"scheduled run":    {"/w/hub/room/u1", "u1", "agent:a:cron:job1", ""},
		"no user":          {"/w/hub/room/u1", "", "agent:a:room:direct:1", ""},
	} {
		ctx := WithToolWorkspace(context.Background(), tc.ws)
		ctx = store.WithUserID(ctx, tc.user)
		ctx = WithToolSessionKey(ctx, tc.session)
		if got := ConversationDir(ctx); got != tc.want {
			t.Errorf("%s: got %q want %q", name, got, tc.want)
		}
	}
}
