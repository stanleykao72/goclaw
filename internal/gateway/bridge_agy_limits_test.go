package gateway

import (
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

func agyBridgeToolNames(t *testing.T, url, token string) map[string]bool {
	t.Helper()
	c, err := mcpclient.NewStreamableHttpClient(url, transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + token}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(t.Context(), mcpgo.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	reply, err := c.ListTools(t.Context(), mcpgo.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range reply.Tools {
		names[tool.Name] = true
	}
	return names
}

// A session's listener puts the limits on every request, so the bridge itself
// refuses tools that run commands. cron.command_enabled is read when the session
// starts: it may come from the database after start-up.
func TestBridgeSessionListenerAppliesAgyLimits(t *testing.T) {
	cfg := config.Default()
	reg := tools.NewRegistry()
	reg.Register(tools.NewCronTool(nil))
	reg.Register(tools.NewSessionsSendTool())
	bridge := mcpbridge.NewBridgeServer(reg, "t", nil, nil, nil, nil, nil)
	listeners := NewBridgeSessionListeners(bridge, "gw-token", nil, (&Server{cfg: cfg}).agyLimits)
	for _, commands := range []bool{false, true} {
		cfg.Cron.CommandEnabled = commands
		url, closer, err := listeners.Start(ResolvedIdentity{AgentID: uuid.New(), UserID: "u"})
		if err != nil {
			t.Fatal(err)
		}
		got := agyBridgeToolNames(t, url, "gw-token")
		_ = closer()
		if got["cron"] == commands || got["sessions_send"] {
			t.Errorf("command crons %v: listed %v", commands, got)
		}
	}
	// Other callers of the same bridge are served as before.
	shared := httptest.NewServer(bridge)
	defer shared.Close()
	if got := agyBridgeToolNames(t, shared.URL, ""); !got["cron"] || !got["sessions_send"] {
		t.Errorf("other callers: listed %v", got)
	}
}
