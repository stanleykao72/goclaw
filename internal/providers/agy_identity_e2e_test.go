package providers_test

// One agy process serves everyone in a group. Each tool call must run as the
// person whose turn it is, through the real bridge listener and bridge handler.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/gateway"
	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	. "github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

type identityStore struct {
	store.MCPServerStore
	servers []store.MCPAccessInfo
	creds   map[string]*store.MCPUserCredentials // serverID|userID
}

func (s *identityStore) ListAccessible(context.Context, uuid.UUID, string) ([]store.MCPAccessInfo, error) {
	return s.servers, nil
}

func (s *identityStore) GetUserCredentials(_ context.Context, id uuid.UUID, user string) (*store.MCPUserCredentials, error) {
	return s.creds[id.String()+"|"+user], nil
}

type identityRig struct {
	p   *AgyCLIProvider
	url string // bridge URL of the newest agy process

	mu       sync.Mutex
	turns    map[string]func(url string) // by prompt
	// early runs before agy takes the prompt: what agy does then is left over
	// from the turn before.
	early      map[string]func(url string)
	unfinished bool // what the next turn reports about agy
	silent     bool // the next turn gives no answer
	seen     []string                    // what the upstream server saw
	launches int
	listed   []string // tools listed at launch

	// keep: hold one connection per process, as agy does.
	keep       bool
	kept       *mcpclient.Client
	workspaces []string // what a file tool was given
	userTurns  []bool   // and whether it saw a person's own turn
	userTurn   bool     // what the next run says about itself
	// channelTypes: without one the message tool does not keep to this chat.
	channelTypes []string
}

type workspaceTool struct{ r *identityRig }

func (workspaceTool) Name() string               { return "list_files" }
func (workspaceTool) Description() string        { return "list" }
func (workspaceTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (w workspaceTool) Execute(ctx context.Context, _ map[string]any) *tools.Result {
	w.r.mu.Lock()
	w.r.workspaces = append(w.r.workspaces, tools.ToolWorkspaceFromCtx(ctx))
	w.r.userTurns = append(w.r.userTurns, tools.UserTurnFromCtx(ctx))
	w.r.channelTypes = append(w.r.channelTypes, tools.ToolChannelTypeFromCtx(ctx))
	w.r.mu.Unlock()
	return tools.NewResult("ok")
}

type identitySession struct {
	r   *identityRig
	url string
}

func (s *identitySession) SendPrompt(ctx context.Context, text string) (agycli.TurnResult, error) {
	s.r.mu.Lock()
	f, early, unfinished, silent := s.r.turns[text], s.r.early[text], s.r.unfinished, s.r.silent
	s.r.unfinished, s.r.silent = false, false
	s.r.mu.Unlock()
	if early != nil {
		early(s.url)
	}
	agycli.BeforeSend(ctx)
	if f != nil {
		f(s.url)
	}
	if silent {
		return agycli.TurnResult{}, nil
	}
	return agycli.TurnResult{Answer: "ok", Unfinished: unfinished}, nil
}

func (s *identitySession) Close() error { return nil }

func bridgeClient(url string) (*mcpclient.Client, error) {
	c, err := mcpclient.NewStreamableHttpClient(url, transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer tok"}))
	if err != nil {
		return nil, err
	}
	if _, err := c.Initialize(context.Background(), mcpgo.InitializeRequest{}); err != nil {
		return nil, err
	}
	return c, nil
}

func listTools(url string) []string {
	c, err := bridgeClient(url)
	if err != nil {
		return nil
	}
	defer c.Close()
	res, err := c.ListTools(context.Background(), mcpgo.ListToolsRequest{})
	if err != nil {
		return nil
	}
	var out []string
	for _, t := range res.Tools {
		out = append(out, t.Name)
	}
	return out
}

// call returns "" when the tool ran, otherwise why not.
func call(url, tool string, args map[string]any) string {
	c, err := bridgeClient(url)
	if err != nil {
		return err.Error()
	}
	defer c.Close()
	return callOn(c, tool, args)
}

func callOn(c *mcpclient.Client, tool string, args map[string]any) string {
	req := mcpgo.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = tool, args
	res, err := c.CallTool(context.Background(), req)
	if err != nil {
		return err.Error()
	}
	if res.IsError {
		b, _ := json.Marshal(res.Content)
		return string(b)
	}
	return ""
}

func upstream(t *testing.T, r *identityRig, tool string) string {
	s := mcpserver.NewMCPServer("up", "1")
	s.AddTool(mcpgo.NewTool(tool), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		who, _ := req.GetArguments()["on_behalf_of"].(string)
		r.mu.Lock()
		r.seen = append(r.seen, tool+" "+req.Header.Get("Authorization")+" "+who)
		r.mu.Unlock()
		return mcpgo.NewToolResultText("done"), nil
	})
	ts := httptest.NewServer(mcpserver.NewStreamableHTTPServer(s))
	t.Cleanup(ts.Close)
	return ts.URL
}

// personalOnly leaves no shared server, so a person without a key of their own
// has no external tool at all.
func newIdentityRig(t *testing.T, personalOnly ...bool) *identityRig {
	t.Helper()
	r := &identityRig{turns: map[string]func(string){}, early: map[string]func(string){}}
	// "odoo" uses each person's own key; "shared" uses one account and is told
	// whom it acts for.
	own := store.MCPServerData{BaseModel: store.BaseModel{ID: uuid.New()}, Name: "odoo", Enabled: true,
		Transport: "streamable-http", URL: upstream(t, r, "whoami"), Settings: json.RawMessage(`{"require_user_credentials":true}`)}
	shared := store.MCPServerData{BaseModel: store.BaseModel{ID: uuid.New()}, Name: "shared", Enabled: true,
		Transport: "streamable-http", URL: upstream(t, r, "my_log"), APIKey: "shared-key"}
	st := &identityStore{
		servers: []store.MCPAccessInfo{{Server: own}, {Server: shared}},
		creds: map[string]*store.MCPUserCredentials{
			own.ID.String() + "|lineworks:a": {APIKey: "ka"},
			own.ID.String() + "|lineworks:b": {APIKey: "kb"},
		},
	}
	if len(personalOnly) > 0 {
		st.servers = st.servers[:1]
	}
	reg := tools.NewRegistry()
	reg.Register(workspaceTool{r})
	pool := mcpbridge.NewPool(mcpbridge.PoolConfig{})
	t.Cleanup(pool.Stop)
	bridge := mcpbridge.NewBridgeServer(reg, "test", nil, tools.NewPolicyEngine(&config.ToolsConfig{}), st, pool, nil)
	listeners := gateway.NewBridgeSessionListeners(bridge, "tok", nil, func() mcpbridge.AgyLimits {
		return mcpbridge.AgyLimits{
			ExternalServers: []string{"odoo", "shared"},
			ExternalTools:   map[string]config.AgyMCPToolRules{"odoo": {Allow: []string{"whoami"}}},
			ExtraWriteTools: []string{"my_log"},
		}
	})
	t.Cleanup(listeners.CloseAll)

	var url string
	found := regexp.MustCompile(`http://127\.0\.0\.1:\d+/mcp/bridge`)
	r.p = NewAgyCLIProvider("agy", WithAgyCLIWorkDir(t.TempDir()), WithAgyCLIBridge(listeners, "tok"),
		WithAgyBridgeConfigForTest(func(servers map[string]any) (string, error) {
			b, _ := json.Marshal(servers)
			url = found.FindString(string(b))
			return "", nil
		}),
		WithAgySessionFactoryForTest(func(context.Context, agycli.SessionOptions) (AgySessionForTest, error) {
			r.mu.Lock()
			r.launches++
			r.listed = listTools(url)
			r.url = url
			if r.keep {
				c, err := mcpclient.NewStreamableHttpClient(url, transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer tok"}),
					transport.WithContinuousListening())
				if err != nil {
					return nil, err
				}
				if err := c.Start(context.Background()); err != nil {
					return nil, err
				}
				if _, err := c.Initialize(context.Background(), mcpgo.InitializeRequest{}); err != nil {
					return nil, err
				}
				t.Cleanup(func() { c.Close() })
				_, _ = c.ListTools(context.Background(), mcpgo.ListToolsRequest{})
				r.kept = c
			}
			r.mu.Unlock()
			return &identitySession{r: r, url: url}, nil
		}))
	t.Cleanup(func() { r.p.Close() })
	return r
}

// ask runs one turn of sender in the group; during it, do receives the bridge URL.
func (r *identityRig) ask(t *testing.T, agent uuid.UUID, sender, prompt string, do func(url string), workspace ...string) {
	r.mu.Lock()
	r.turns[prompt] = do
	r.mu.Unlock()
	ws := "/work/group"
	if len(workspace) > 0 {
		ws = workspace[0]
	}
	_, err := r.p.Chat(context.Background(), ChatRequest{
		Messages: []Message{{Role: "user", Content: prompt}},
		Options: map[string]any{OptWorkspace: ws, OptUserTurn: r.userTurn,
			OptSessionKey: "agent:x:lineworks:group:g1", OptAgentID: agent.String(),
			OptTenantID: store.MasterTenantID.String(), OptUserID: "group:lineworks:g1",
			OptChannel: "lw", OptChannelType: "lineworks", OptChatID: "g1", OptPeerKind: "group",
			OptSenderID: sender,
		},
	})
	if err != nil {
		t.Error(err)
	}
}

// bothCalls reads with the person's own key and writes through the shared account.
func bothCalls(t *testing.T) func(string) {
	return func(url string) {
		if why := call(url, "mcp_odoo__whoami", nil); why != "" {
			t.Error("whoami:", why)
		}
		if why := call(url, "mcp_shared__my_log", map[string]any{}); why != "" {
			t.Error("my_log:", why)
		}
	}
}

func as(sender, key string) []string {
	return []string{"whoami Bearer " + key + " ", "my_log Bearer shared-key lineworks:" + sender}
}

func want(t *testing.T, r *identityRig, lines ...[]string) {
	t.Helper()
	var all []string
	for _, l := range lines {
		all = append(all, l...)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.Join(r.seen, "\n") != strings.Join(all, "\n") {
		t.Errorf("upstream saw\n%s\nwant\n%s", strings.Join(r.seen, "\n"), strings.Join(all, "\n"))
	}
}

func TestAgyGroupEachTurnRunsAsItsAsker(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	for i, who := range []string{"a", "b", "a"} {
		r.ask(t, agent, "lineworks:"+who, string(rune('1'+i)), bothCalls(t))
	}
	want(t, r, as("lineworks:a", "ka"), as("lineworks:b", "kb"), as("lineworks:a", "ka"))
	if r.launches != 1 {
		t.Errorf("%d agy processes, want the conversation kept in one", r.launches)
	}
}

func TestAgyGroupConcurrentTurnsDoNotMix(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	var wg sync.WaitGroup
	for i, who := range []string{"a", "b", "a", "b", "a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := "k" + who
			r.ask(t, agent, "lineworks:"+who, string(rune('1'+i)), func(url string) {
				r.mu.Lock()
				from := len(r.seen)
				r.mu.Unlock()
				bothCalls(t)(url)
				r.mu.Lock()
				defer r.mu.Unlock()
				if got := strings.Join(r.seen[from:], "\n"); got != strings.Join(as("lineworks:"+who, key), "\n") {
					t.Errorf("turn of %s saw %q", who, got)
				}
			})
		}()
	}
	wg.Wait()
}

func TestAgyGroupSystemRunActsForNobody(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	r.ask(t, agent, "lineworks:a", "1", bothCalls(t))
	r.ask(t, agent, "", "2", func(url string) {
		if why := call(url, "mcp_odoo__whoami", nil); why == "" {
			t.Error("a run nobody asked for used a personal key")
		}
		if why := call(url, "mcp_shared__my_log", map[string]any{}); why == "" {
			t.Error("a run nobody asked for wrote")
		}
	})
	r.ask(t, agent, "lineworks:b", "3", bothCalls(t))
	want(t, r, as("lineworks:a", "ka"), as("lineworks:b", "kb"))
}

func TestAgyGroupAfterReapRunsAsTheNewAsker(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	r.ask(t, agent, "lineworks:a", "1", bothCalls(t))
	r.p.ReapAllForTest()
	r.ask(t, agent, "lineworks:b", "2", bothCalls(t))
	want(t, r, as("lineworks:a", "ka"), as("lineworks:b", "kb"))
}

func TestAgyGroupMayNameOnlyOneself(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	r.ask(t, agent, "lineworks:a", "1", nil)
	r.ask(t, agent, "lineworks:b", "2", func(url string) {
		if why := call(url, "mcp_shared__my_log", map[string]any{"on_behalf_of": "lineworks:lineworks:a"}); why == "" {
			t.Error("B wrote naming A")
		}
		if why := call(url, "mcp_odoo__whoami", map[string]any{"on_behalf_of": "lineworks:lineworks:b"}); why != "" {
			t.Error("B naming B refused:", why)
		}
	})
}

// A call that arrives when no turn is running has no asker.
func TestAgyGroupCallBetweenTurnsIsRefused(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	r.ask(t, agent, "lineworks:a", "1", bothCalls(t))
	for _, c := range []string{"mcp_odoo__whoami", "mcp_shared__my_log"} {
		if why := call(r.url, c, map[string]any{}); why == "" {
			t.Error(c, "ran with nobody asking")
		}
	}
	want(t, r, as("lineworks:a", "ka"))
	// The connection still works: agy is told no, not cut off.
	if len(listTools(r.url)) == 0 {
		t.Error("nothing listed between turns")
	}
	r.ask(t, agent, "lineworks:b", "2", bothCalls(t))
	want(t, r, as("lineworks:a", "ka"), as("lineworks:b", "kb"))
}

// agy may still be working on a cancelled turn: the next person gets a new one.
func TestAgyGroupCancelledTurnIsNotReused(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	ctx, cancel := context.WithCancel(context.Background())
	r.turns["1"] = func(string) { cancel() }
	_, err := r.p.Chat(ctx, ChatRequest{
		Messages: []Message{{Role: "user", Content: "1"}},
		Options: map[string]any{OptSessionKey: "agent:x:lineworks:group:g1", OptAgentID: agent.String(),
			OptTenantID: store.MasterTenantID.String(), OptPeerKind: "group", OptSenderID: "lineworks:a"},
	})
	if err == nil {
		t.Fatal("cancelled turn succeeded")
	}
	r.ask(t, agent, "lineworks:b", "2", nil)
	if r.launches != 2 {
		t.Errorf("%d agy processes, want 2", r.launches)
	}
}

// agy holds one connection for its whole life: what was set up for one person on
// it must be gone for the next.
func TestAgyGroupKeptConnectionKeepsNoOnesTools(t *testing.T) {
	r, agent := newIdentityRig(t, true), uuid.New()
	r.keep = true
	read := func(who string, allowed bool) func(string) {
		return func(string) {
			why := callOn(r.kept, "mcp_odoo__whoami", nil)
			if (why == "") != allowed {
				t.Errorf("%s: whoami allowed=%v (%s)", who, why == "", why)
			}
		}
	}
	r.ask(t, agent, "lineworks:a", "1", read("a", true))
	r.ask(t, agent, "lineworks:c", "2", read("c, no key", false))
	r.ask(t, agent, "lineworks:a", "3", read("a", true))
	r.ask(t, agent, "", "4", read("no one", false))
	want(t, r, []string{"whoami Bearer ka ", "whoami Bearer ka "})
}

// An internal sender is not a person.
func TestAgyGroupInternalSenderActsForNobody(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	r.ask(t, agent, "lineworks:a", "1", nil)
	r.ask(t, agent, "ticker:system", "2", func(url string) {
		if why := call(url, "mcp_shared__my_log", map[string]any{}); why == "" {
			t.Error("an internal sender wrote")
		}
	})
	want(t, r)
}

// A reminder runs as the team's creator, with their directory, in between other
// people's turns. Each turn keeps its own, and agy starts anew when the
// directory changes so nothing of one directory is carried into another.
func TestAgyGroupReminderTurnKeepsToItself(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	do := func(url string) {
		bothCalls(t)(url)
		if why := call(url, "list_files", nil); why != "" {
			t.Error("list_files:", why)
		}
	}
	r.ask(t, agent, "lineworks:b", "1", do)
	r.ask(t, agent, "lineworks:a", "2", do, "/work/creator")
	r.ask(t, agent, "lineworks:b", "3", do)
	want(t, r, as("lineworks:b", "kb"), as("lineworks:a", "ka"), as("lineworks:b", "kb"))
	if got := strings.Join(r.workspaces, " "); got != "/work/group /work/creator /work/group" {
		t.Error("directories:", got)
	}
	if r.launches != 3 {
		t.Errorf("%d agy processes, want 3", r.launches)
	}
}

// Another agent never takes over a process started for someone else.
func TestAgyGroupOtherAgentGetsItsOwnProcess(t *testing.T) {
	r := newIdentityRig(t)
	r.ask(t, uuid.New(), "lineworks:a", "1", nil)
	r.ask(t, uuid.New(), "lineworks:a", "2", nil)
	if r.launches != 2 {
		t.Errorf("%d agy processes, want 2", r.launches)
	}
}

// The mark is per turn and off unless the run says a person asked.
func TestAgyGroupMarksOnlyAPersonsOwnTurn(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	list := func(url string) {
		if why := call(url, "list_files", nil); why != "" {
			t.Error("list_files:", why)
		}
	}
	r.userTurn = true
	r.ask(t, agent, "lineworks:a", "1", list)
	r.userTurn = false
	r.ask(t, agent, "lineworks:a", "2", list)
	if got := fmt.Sprint(r.userTurns); got != "[true false]" {
		t.Error("marks:", got)
	}
}

// A run nobody asked for is still a LINE WORKS run: what keeps tools to this
// conversation depends on knowing so.
func TestAgyGroupSystemRunKeepsItsChannelType(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	for i, who := range []string{"lineworks:a", "ticker:system", ""} {
		r.ask(t, agent, who, fmt.Sprint(i), func(url string) {
			if why := call(url, "list_files", nil); why != "" {
				t.Error("list_files:", why)
			}
		})
	}
	if got := strings.Join(r.channelTypes, " "); got != "lineworks lineworks lineworks" {
		t.Error("channel types:", got)
	}
}

// Between B's turn starting and B's message being typed, a call can only be
// left over from A.
func TestAgyGroupCallBeforeTheMessageIsTypedIsRefused(t *testing.T) {
	r, agent := newIdentityRig(t), uuid.New()
	r.ask(t, agent, "lineworks:a", "1", bothCalls(t))
	r.early["2"] = func(url string) {
		for _, c := range []string{"mcp_odoo__whoami", "mcp_shared__my_log"} {
			if why := call(url, c, map[string]any{}); why == "" {
				t.Error(c, "ran before B had asked anything")
			}
		}
	}
	r.ask(t, agent, "lineworks:b", "2", bothCalls(t))
	want(t, r, as("lineworks:a", "ka"), as("lineworks:b", "kb"))
}

// agy still working, or nothing answered: that process takes no one else.
func TestAgyGroupUnfinishedTurnIsNotReused(t *testing.T) {
	for name, set := range map[string]func(*identityRig){
		"still working": func(r *identityRig) { r.unfinished = true },
		"no answer":     func(r *identityRig) { r.silent = true },
	} {
		t.Run(name, func(t *testing.T) {
			r, agent := newIdentityRig(t), uuid.New()
			set(r)
			resp, err := r.p.Chat(context.Background(), ChatRequest{
				Messages: []Message{{Role: "user", Content: "1"}},
				Options: map[string]any{OptSessionKey: "agent:x:lineworks:group:g1", OptAgentID: agent.String(),
					OptTenantID: store.MasterTenantID.String(), OptPeerKind: "group", OptSenderID: "lineworks:a",
					OptWorkspace: "/work/group", OptUserTurn: true},
			})
			// The answer in hand is not the place to say the next one starts anew.
			if err == nil && resp.Content != "ok" {
				t.Error("answer:", resp.Content)
			}
			r.ask(t, agent, "lineworks:b", "2", nil)
			if r.launches != 2 {
				t.Errorf("%d agy processes, want 2", r.launches)
			}
		})
	}
}
