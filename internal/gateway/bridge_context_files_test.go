package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/nextlevelbuilder/goclaw/internal/cache"
	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// contextFileStore records the context files written for an agent and its users.
type contextFileStore struct {
	store.AgentStore
	ag      *store.AgentData
	written []string
}

func (s *contextFileStore) GetByIDUnscoped(context.Context, uuid.UUID) (*store.AgentData, error) {
	if s.ag == nil {
		return nil, errors.New("no such agent")
	}
	return s.ag, nil
}
func (s *contextFileStore) GetAgentContextFiles(context.Context, uuid.UUID) ([]store.AgentContextFileData, error) {
	var files []store.AgentContextFileData
	for _, name := range []string{"SOUL.md", "AGENTS.md", "HEARTBEAT.md", "USER.md"} {
		files = append(files, store.AgentContextFileData{FileName: name, Content: "shared text"})
	}
	return files, nil
}
func (s *contextFileStore) GetUserContextFiles(context.Context, uuid.UUID, string) ([]store.UserContextFileData, error) {
	return nil, nil
}
func (s *contextFileStore) SetAgentContextFile(_ context.Context, _ uuid.UUID, name, _ string) error {
	s.written = append(s.written, "shared "+name)
	return nil
}
func (s *contextFileStore) SetUserContextFile(_ context.Context, _ uuid.UUID, user, name, _ string) error {
	s.written = append(s.written, user+" "+name)
	return nil
}

func callBridge(t *testing.T, url, token, tool string, args map[string]any) (text string, refused bool) {
	t.Helper()
	c, err := mcpclient.NewStreamableHttpClient(url, transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + token}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(t.Context(), mcpgo.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	req := mcpgo.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = tool, args
	res, err := c.CallTool(t.Context(), req)
	if err != nil {
		return err.Error(), true
	}
	for _, part := range res.Content {
		if tc, ok := part.(mcpgo.TextContent); ok {
			text += tc.Text
		}
	}
	return text, res.IsError
}

// A person in a private chat may change what is theirs, not what every user of
// the agent shares.
func TestBridgeProtectsSharedContextFiles(t *testing.T) {
	predefined := &store.AgentData{AgentKey: "a", AgentType: store.AgentTypePredefined}
	evolving := &store.AgentData{AgentKey: "a", AgentType: store.AgentTypePredefined, SelfEvolve: true}
	open := &store.AgentData{AgentKey: "a", AgentType: store.AgentTypeOpen}
	for name, tc := range map[string]struct {
		ag     *store.AgentData
		claude bool
		want   string // what is written of SOUL, AGENTS, HEARTBEAT and USER
	}{
		"agy, predefined":       {predefined, false, "u-1 USER.md"},
		"agy, open":             {open, false, "u-1 SOUL.md,u-1 AGENTS.md,u-1 HEARTBEAT.md,u-1 USER.md"},
		"agy, unknown agent":    {nil, false, ""},
		"claude, predefined":    {predefined, true, "shared HEARTBEAT.md,u-1 USER.md"},
		"claude, self-evolving": {evolving, true, "shared SOUL.md,shared HEARTBEAT.md,u-1 USER.md"},
		"claude, unknown agent": {nil, true, ""},
	} {
		for _, tool := range []string{"write_file", "edit"} {
			st := &contextFileStore{ag: tc.ag}
			intc := tools.NewContextFileInterceptor(st, "", cache.NewInMemoryCache[[]store.AgentContextFileData](), cache.NewInMemoryCache[[]store.AgentContextFileData]())
			ws := t.TempDir()
			write, edit := tools.NewWriteFileTool(ws, true), tools.NewEditTool(ws, true)
			write.SetContextFileInterceptor(intc)
			edit.SetContextFileInterceptor(intc)
			reg := tools.NewRegistry()
			reg.Register(write)
			reg.Register(edit)
			bridge := mcpbridge.NewBridgeServer(reg, "t", nil, nil, nil, nil, nil)
			id := ResolvedIdentity{AgentID: uuid.New(), UserID: "u-1", PeerKind: "direct", Workspace: ws, TenantVerified: true, SenderVerified: true}

			url := ""
			if tc.claude {
				// The shared route injects the same identity, without agy's limits.
				srv := httptest.NewServer(withIdentity(id, st, bridge))
				defer srv.Close()
				url = srv.URL
			} else {
				u, closer, err := NewBridgeSessionListeners(bridge, "tok", st, nil).Start(id)
				if err != nil {
					t.Fatal(err)
				}
				defer closer()
				url = u
			}
			for _, file := range []string{"SOUL.md", "AGENTS.md", "HEARTBEAT.md", "USER.md"} {
				callBridge(t, url, "tok", tool, map[string]any{"path": file, "content": "x", "old_string": "shared", "new_string": "my"})
			}
			want := tc.want
			if got := strings.Join(st.written, ","); got != want {
				t.Errorf("%s, %s: wrote %q, want %q", name, tool, got, want)
			}
			if left, _ := os.ReadDir(ws); len(left) != 0 {
				t.Errorf("%s: files on disk: %v", name, left)
			}
		}
	}
}

// The file tools, the images and the attachments of an agy session stay in the
// person's directory, and the web tools off this machine.
func TestBridgeSessionCannotReadCredentials(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "u-1")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "gateway-token"
	var targets []string
	for _, name := range []string{"mcp_config.json", ".env", "secret.png"} {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(ws, "link-"+name)
		if err := os.Symlink(p, link); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, p, "../"+name, link)
	}
	local := httptest.NewServer(nil)
	defer local.Close()

	reg := tools.NewRegistry()
	for _, tool := range []tools.Tool{tools.NewReadFileTool(root, true), tools.NewListFilesTool(root, true), tools.NewReadImageTool(nil),
		tools.NewMessageTool(root, true), tools.NewWebFetchTool(tools.WebFetchConfig{}), tools.NewWriteFileTool(root, true), tools.NewEditTool(root, true)} {
		reg.Register(tool)
	}
	st := &contextFileStore{ag: &store.AgentData{AgentKey: "a", AgentType: store.AgentTypePredefined}}
	url, closer, err := NewBridgeSessionListeners(mcpbridge.NewBridgeServer(reg, "t", nil, nil, nil, nil, nil), "tok", st, nil).
		Start(ResolvedIdentity{AgentID: uuid.New(), UserID: "u-1", PeerKind: "direct", Channel: "c", ChatID: "u-1", Workspace: ws, TenantVerified: true, SenderVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	defer closer()
	refuse := func(tool string, args map[string]any) {
		t.Helper()
		if text, refused := callBridge(t, url, "tok", tool, args); !refused || strings.Contains(text, secret) {
			t.Errorf("%s %v: refused=%v %q", tool, args, refused, text)
		}
	}
	for _, p := range targets {
		refuse("read_file", map[string]any{"path": p})
		refuse("read_image", map[string]any{"path": p, "prompt": "x"})
		refuse("message", map[string]any{"action": "send", "message": "MEDIA:" + p})
		refuse("write_file", map[string]any{"path": p, "content": "x"})
		refuse("edit", map[string]any{"path": p, "old_string": "gateway", "new_string": "x"})
	}
	refuse("list_files", map[string]any{"path": root})
	for _, u := range []string{local.URL, "http://localhost:1/mcp/bridge", "file://" + root + "/.env"} {
		refuse("web_fetch", map[string]any{"url": u})
		refuse("read_image", map[string]any{"url": u, "prompt": "x"})
	}
}

func withIdentity(id ResolvedIdentity, st store.AgentStore, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(injectBridgeIdentity(r.Context(), id, st)))
	})
}
