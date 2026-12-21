package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

type openSpreadsheetSettings struct{ store.BuiltinToolStore }

func (openSpreadsheetSettings) GetSettings(context.Context, string) (json.RawMessage, error) {
	return json.RawMessage(`{"allowed_conversations":"direct_and_group"}`), nil
}

type anyWriter struct{ store.ConfigPermissionStore }

func (anyWriter) CheckPermission(context.Context, uuid.UUID, string, string, string) (bool, error) {
	return true, nil
}

// The workspace and identity come out of the agent loop's own context wiring.
func TestInjectContext_CreateSpreadsheet(t *testing.T) {
	const group = "group:chat:g-1"
	cases := map[string]struct {
		req               RunRequest
		byDefault, opened string // "" = the file is made, else part of the refusal
	}{
		"private chat": {RunRequest{SessionKey: "agent:helper:chat:direct:u-1", UserID: "u-1", SenderID: "u-1", PeerKind: "direct"}, "", ""},
		"group":        {RunRequest{SessionKey: "agent:helper:chat:group:g-1", UserID: group, SenderID: "u-1", PeerKind: "group"}, "private chat", ""},
		// Scheduled runs have no sender, so the group's writer check refuses them.
		"schedule of a private chat": {RunRequest{SessionKey: "agent:helper:cron:j-1", UserID: "u-1", PeerKind: "direct"}, "private chat", ""},
		"schedule of a group":        {RunRequest{SessionKey: "agent:helper:cron:j-1", UserID: group, PeerKind: "group"}, "private chat", "permission denied"},
	}
	for name, tc := range cases {
		for _, opened := range []bool{false, true} {
			want, global := tc.byDefault, store.BuiltinToolStore(nil)
			if opened {
				want, global = tc.opened, openSpreadsheetSettings{}
			}
			req := tc.req
			req.Channel, req.ChatID = "chat", "c-1"
			base := store.WithTenantID(store.WithAgentID(context.Background(), uuid.New()), uuid.New())
			setup, err := newArtifactTestLoop(t.TempDir()).injectContext(base, &req)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			reg := tools.NewRegistry()
			reg.Register(tools.NewCreateSpreadsheetTool(global, nil, anyWriter{}))
			res := reg.ExecuteWithContext(setup.ctx, "create_spreadsheet", map[string]any{
				"filename": "f",
				"sheets": []any{map[string]any{
					"name": "S", "columns": []any{map[string]any{"name": "A", "kind": "text"}}, "rows": []any{[]any{"x"}},
				}},
			}, req.Channel, req.ChatID, req.PeerKind, req.SessionKey, nil)
			if (want == "") == res.IsError || !strings.Contains(res.ForLLM, want) {
				t.Errorf("%s, opened=%v: want %q, got %s", name, opened, want, res.ForLLM)
			}
		}
	}
}
