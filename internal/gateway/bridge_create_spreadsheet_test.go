package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// An assistant run by a command line engine reaches the tool through the bridge.
// The identity the bridge injects must be enough to tell the conversation and
// its directory.
func TestBridgeIdentity_CreateSpreadsheet(t *testing.T) {
	cases := map[string]struct {
		id   ResolvedIdentity
		want bool
	}{
		"private chat": {ResolvedIdentity{UserID: "u-1", PeerKind: "direct", SessionKey: "agent:helper:chat:direct:u-1"}, true},
		"group":        {ResolvedIdentity{UserID: "group:chat:g-1", PeerKind: "group", SessionKey: "agent:helper:chat:group:g-1"}, false},
		"schedule":     {ResolvedIdentity{UserID: "u-1", PeerKind: "direct", SessionKey: "agent:helper:cron:job-1"}, false},
		"no session":   {ResolvedIdentity{UserID: "u-1", PeerKind: "direct"}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.id.AgentID = uuid.New()
			tc.id.Workspace = filepath.Join(t.TempDir(), tools.SanitizePathSegment(tc.id.UserID))
			if err := os.Mkdir(tc.id.Workspace, 0o755); err != nil {
				t.Fatal(err)
			}
			ctx := injectBridgeIdentity(context.Background(), tc.id, nil)
			res := tools.NewCreateSpreadsheetTool(nil, nil, nil).Execute(ctx, map[string]any{
				"filename": "f",
				"sheets": []any{map[string]any{
					"name": "S", "columns": []any{map[string]any{"name": "A", "kind": "text"}}, "rows": []any{[]any{"x"}},
				}},
			})
			if res.IsError == tc.want {
				t.Fatalf("allowed=%v, want %v: %s", !res.IsError, tc.want, res.ForLLM)
			}
			if !tc.want && !strings.Contains(res.ForLLM, "private chat") {
				t.Errorf("refused for another reason: %s", res.ForLLM)
			}
		})
	}
}
