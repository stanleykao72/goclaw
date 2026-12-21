package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	mcpclient "github.com/mark3labs/mcp-go/client"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// A tool added to the bridge fails here until someone decides whether agy may
// use it: add it to agyBridgeTools, or to agycli.BridgeToolsDenied if it can run
// commands on the host. Until then the bridge refuses it to agy.
func TestEveryBridgeToolIsSortedForAgy(t *testing.T) {
	for _, set := range []map[string]bool{BridgeToolNames, bridgeSurfaceCap, agyBridgeTools} {
		for name := range set {
			if agyBridgeTools[name] == slices.Contains(agycli.BridgeToolsDenied, name) {
				t.Errorf("%s must be either allowed or denied for agy", name)
			}
		}
	}
	for _, name := range []string{"exec", "workstation_exec", "delegate", "sessions_send", "team_tasks", "browser"} {
		if agyBridgeTools[name] {
			t.Errorf("%s can run commands on the host", name)
		}
	}
}

func agyCaller(l AgyLimits) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		ctx = store.WithAgentID(ctx, uuid.New())
		return WithAgyLimits(store.WithMemoryMode(ctx, store.MemoryModeBoth), l)
	}
}

// Through the real bridge: what agy may not use is neither listed nor run, and
// other callers are not affected.
func TestBridgeRefusesAgyWhatRunsCommands(t *testing.T) {
	names := []string{"list_files", "cron", "exec", "sessions_send", "team_tasks", "browser"} // delegate is served to nobody
	everyone := func(ctx context.Context) context.Context { return store.WithMemoryMode(ctx, store.MemoryModeBoth) }
	for who, tc := range map[string]struct {
		inject func(context.Context) context.Context
		want   []string
	}{
		"claude":                 {everyone, names},
		"agy":                    {agyCaller(AgyLimits{}), []string{"list_files", "cron"}},
		"agy as a subagent":      {agyCaller(AgyLimits{Subagent: true}), []string{"list_files"}},
		"agy without an agent":   {func(ctx context.Context) context.Context { return WithAgyLimits(everyone(ctx), AgyLimits{}) }, nil},
		"agy with command crons": {agyCaller(AgyLimits{CronCommands: true}), []string{"list_files"}},
	} {
		h := newBridgeHarness(t, names, tc.inject)
		listed := h.listed(t)
		for _, name := range names {
			h.rpc(t, "tools/call", map[string]any{"name": name, "arguments": map[string]any{}})
			want := slices.Contains(tc.want, name)
			if ran := h.runs[name] == 1; ran != want || slices.Contains(listed, name) != want {
				t.Errorf("%s: %s ran=%v listed=%v, want %v", who, name, ran, slices.Contains(listed, name), want)
			}
		}
	}
}

// A cron job may not hand work to another agent or provider, or be a command.
func TestBridgeRefusesAgyCronJobsForOthers(t *testing.T) {
	job := func(part, field string) map[string]any {
		return map[string]any{"action": "add", part: map[string]any{"name": "n", "message": "m", "schedule": map[string]any{}, field: "x"}}
	}
	h := newBridgeHarness(t, []string{"cron"}, func(ctx context.Context) context.Context {
		return tools.WithToolChatID(tools.WithToolChannel(agyCaller(AgyLimits{})(ctx), "ch"), "c1")
	})
	for _, part := range []string{"job", "patch"} {
		for _, field := range []string{"agentId", "AgentID", "provider", "providerId", "model", "command", "commandArgv"} {
			h.rpc(t, "tools/call", map[string]any{"name": "cron", "arguments": job(part, field)})
			if h.runs["cron"] != 0 {
				t.Fatalf("%s.%s was accepted", part, field)
			}
		}
	}
	// Nor may its result go to another conversation.
	for _, part := range []string{"job", "patch"} {
		for _, field := range []string{"channel", "to", "deliverChannel", "deliverTo"} {
			h.rpc(t, "tools/call", map[string]any{"name": "cron", "arguments": job(part, field)})
		}
	}
	h.rpc(t, "tools/call", map[string]any{"name": "cron", "arguments": map[string]any{"action": "runs"}}) // of all jobs
	if h.runs["cron"] != 0 {
		t.Error("another recipient or everyone's run log was accepted")
	}
	own := job("job", "name")
	own["job"].(map[string]any)["channel"], own["job"].(map[string]any)["to"] = "ch", "c1"
	h.rpc(t, "tools/call", map[string]any{"name": "cron", "arguments": own})
	h.rpc(t, "tools/call", map[string]any{"name": "cron", "arguments": job("job", "message")})
	if h.runs["cron"] != 2 {
		t.Error("an ordinary reminder must be accepted")
	}
}

// Three external servers, two of them with a name or tool prefix that looks like
// the listed one: only the listed one is served.
func TestBridgeServesAgyOnlyListedServers(t *testing.T) {
	calls := map[string]*int32{}
	server := func(name, prefix string) store.MCPAccessInfo {
		n := new(int32)
		calls[name] = n
		s := mcpserver.NewMCPServer(name, "1")
		s.AddTool(mcpgo.NewTool("delete"), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			atomic.AddInt32(n, 100)
			return mcpgo.NewToolResultText("deleted"), nil
		})
		s.AddTool(mcpgo.NewTool("search_records"), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			atomic.AddInt32(n, 1)
			return mcpgo.NewToolResultText("ok"), nil
		})
		ts := httptest.NewServer(mcpserver.NewStreamableHTTPServer(s))
		t.Cleanup(ts.Close)
		return store.MCPAccessInfo{Server: store.MCPServerData{BaseModel: store.BaseModel{ID: uuid.New()}, Name: name,
			Enabled: true, Transport: "streamable-http", URL: ts.URL, ToolPrefix: prefix}}
	}
	st := newFakeBridgeStore([]store.MCPAccessInfo{server("odoo", ""), server("odoo-copy", "odoo_"), server("other", "")})
	pool := NewPool(PoolConfig{})
	t.Cleanup(pool.Stop)
	bridge := NewBridgeServer(tools.NewRegistry(), "test", nil, tools.NewPolicyEngine(&config.ToolsConfig{}), st, pool, nil)

	serve := func(limit *AgyLimits) *mcpclient.Client {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := store.WithTenantID(store.WithAgentID(r.Context(), uuid.New()), store.MasterTenantID)
			if limit != nil {
				ctx = WithAgyLimits(ctx, *limit)
			}
			bridge.ServeHTTP(w, r.WithContext(ctx))
		}))
		t.Cleanup(srv.Close)
		c, err := mcpclient.NewStreamableHttpClient(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if _, err := c.Initialize(t.Context(), mcpgo.InitializeRequest{}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	all := []string{"mcp_odoo__search_records", "mcp_odoo___search_records", "mcp_other__search_records"}
	deletes := []string{"mcp_odoo__delete", "mcp_odoo___delete", "mcp_other__delete"}
	mayDelete := map[string]config.AgyMCPToolRules{"odoo": {Allow: []string{"delete"}, Deny: []string{"search_records"}}}
	for who, tc := range map[string]struct {
		limit *AgyLimits
		want  []string
	}{
		"claude":          {nil, slices.Concat(all, deletes)},
		"agy":             {&AgyLimits{ExternalServers: []string{"odoo"}}, all[:1]},
		"agy, tool lists": {&AgyLimits{ExternalServers: []string{"odoo"}, ExternalTools: mayDelete}, deletes[:1]},
		"agy, no list":    {&AgyLimits{}, nil},
		"agy, two":        {&AgyLimits{ExternalServers: []string{"odoo", "other"}}, []string{all[0], all[2]}},
		"agy, by looks":   {&AgyLimits{ExternalServers: []string{"mcp_other", "odoo_copy"}}, nil},
	} {
		var listed []string
		if reply, err := serve(tc.limit).ListTools(t.Context(), mcpgo.ListToolsRequest{}); err != nil {
			t.Errorf("%s: %v", who, err)
		} else {
			for _, tool := range reply.Tools {
				listed = append(listed, tool.Name)
			}
		}
		slices.Sort(listed)
		want := slices.Sorted(slices.Values(tc.want))
		if !slices.Equal(listed, want) {
			t.Errorf("%s: listed %v, want %v", who, listed, want)
		}
	}
	c := serve(&AgyLimits{ExternalServers: []string{"odoo"}})
	for _, name := range slices.Concat(all, deletes) {
		call := mcpgo.CallToolRequest{}
		call.Params.Name = name
		_, _ = c.CallTool(t.Context(), call)
	}
	if *calls["odoo"] != 1 || *calls["odoo-copy"] != 0 || *calls["other"] != 0 {
		t.Errorf("calls: odoo=%d odoo-copy=%d other=%d", *calls["odoo"], *calls["odoo-copy"], *calls["other"])
	}
}

// Only what is listed is used, whatever a name may suggest. agy reads, adds and
// changes records without asking (decision 1120); it never deletes, runs any
// method, calls any address or touches the identity of a chat account, even
// when the configuration says otherwise.
func TestAgyExternalToolRules(t *testing.T) {
	var none config.AgyMCPToolRules
	for _, name := range []string{"list_models", "get_model_fields", "search_records", "read_records", "count_records",
		"aggregate_records", "full_text_search", "list_attachments", "read_attachment",
		"read_daily_log", "list_my_daily_logs", "list_my_todos", "get_field_progress", "list_field_positions",
		"get_field_session_context", "list_projects", "get_weekly_report", "list_vendor_tasks",
		"create_records", "write_records", "upload_attachment", "create_daily_log", "autofill_daily_log",
		"submit_daily_log", "link_daily_log_to_weekly", "create_my_todo", "create_timesheet", "mark_task_done",
		"report_task_progress", "upload_task_photo", "add_report_item",
		"toggle_report_resolved", "cad_date", "gantt", "dashboard", "spreadsheet"} {
		if !agyMayUseExternal(none, name) {
			t.Errorf("%s is refused", name)
		}
	}
	never := []string{"unlink_records", "execute_method", "call_json_api", "call_http_api", "resolve_channel_identity",
		"update_channel_identity", "orm", "http"}
	for _, name := range append([]string{"", "create_helpdesk_ticket", "log_conversation", "get_pending_outbound_messages", "sync_specs_to_tasks",
		"sync_tasks_to_specs", "search_specs", "analyze_delta_specs", "content", "specs", "sync", "get_access_token",
		"fetch_process_payment", "query_sql", "read_record", "Search_Records", "search_records ", "Write_Records",
		"list_something_else",
		// The field recorder writes as superuser for whoever the arguments name.
		"start_field_session", "move_field_next", "end_field_session", "save_field_measurement", "save_field_quantity",
		"correct_field_last", "apply_field_same", "mark_field_status", "upload_field_photo"}, never...) {
		if agyMayUseExternal(none, name) {
			t.Errorf("%s was allowed", name)
		}
	}
	rules := config.AgyMCPToolRules{Allow: append([]string{"log_conversation", "both"}, never...), Deny: []string{"read_attachment", "write_records", "both"}}
	for name, want := range map[string]bool{"log_conversation": true, "both": false, "read_attachment": false,
		"read_records": true, "write_records": false, "create_records": true} {
		if agyMayUseExternal(rules, name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
	for _, name := range never {
		if agyMayUseExternal(rules, name) {
			t.Errorf("%s was allowed by the configuration", name)
		}
	}
}

// The server trusts these arguments of an account that may act for others. From
// agy they are taken only when they name the person it is talking to.
func TestAgyActsOnlyForTheVerifiedSender(t *testing.T) {
	const me = "lineworks:u-1"
	as := func(channelType, sender string) context.Context {
		return store.WithSenderID(tools.WithToolChannelType(WithAgyLimits(context.Background(), AgyLimits{}), channelType), sender)
	}
	for name, tc := range map[string]struct {
		ctx     context.Context
		value   any
		refused bool
	}{
		"me":                 {as("lineworks", "u-1"), me, false},
		"someone else":       {as("lineworks", "u-1"), "lineworks:u-2", true},
		"other channel":      {as("telegram", "u-1"), me, true},
		"empty":              {as("lineworks", "u-1"), "", true},
		"no string":          {as("lineworks", "u-1"), []any{me}, true},
		"nobody verified":    {as("lineworks", ""), "lineworks:", true},
		"no channel":         {as("", "u-1"), ":u-1", true},
		"not agy, unchanged": {context.Background(), "lineworks:u-2", false},
	} {
		for _, arg := range []string{"on_behalf_of", "on_behalf_of_partner"} {
			if why := agyDelegationRefusal(tc.ctx, map[string]any{"model": "x", arg: tc.value}); (why != "") != tc.refused {
				t.Errorf("%s, %s: %q", name, arg, why)
			}
		}
	}
	if why := agyDelegationRefusal(as("lineworks", "u-1"), map[string]any{"model": "x"}); why != "" {
		t.Errorf("without the arguments: %q", why)
	}
}

// Refused through the bridge, the call does not reach the server.
func TestBridgeRefusesAgyDelegation(t *testing.T) {
	var got atomic.Value
	var calls atomic.Int32
	s := mcpserver.NewMCPServer("odoo", "1")
	s.AddTool(mcpgo.NewTool("search_records"), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		calls.Add(1)
		got.Store(fmt.Sprint(req.GetArguments()["on_behalf_of"]))
		return mcpgo.NewToolResultText("ok"), nil
	})
	ts := httptest.NewServer(mcpserver.NewStreamableHTTPServer(s))
	t.Cleanup(ts.Close)
	st := newFakeBridgeStore([]store.MCPAccessInfo{{Server: store.MCPServerData{BaseModel: store.BaseModel{ID: uuid.New()}, Name: "odoo",
		Enabled: true, Transport: "streamable-http", URL: ts.URL}}})
	pool := NewPool(PoolConfig{})
	t.Cleanup(pool.Stop)
	bridge := NewBridgeServer(tools.NewRegistry(), "test", nil, tools.NewPolicyEngine(&config.ToolsConfig{}), st, pool, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithTenantID(store.WithAgentID(r.Context(), uuid.New()), store.MasterTenantID)
		ctx = store.WithSenderID(tools.WithToolChannelType(ctx, "lineworks"), "u-1")
		bridge.ServeHTTP(w, r.WithContext(WithAgyLimits(ctx, AgyLimits{ExternalServers: []string{"odoo"}})))
	}))
	t.Cleanup(srv.Close)
	c, err := mcpclient.NewStreamableHttpClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := c.Initialize(t.Context(), mcpgo.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	for who, want := range map[string]int32{"lineworks:u-2": 0, "lineworks:u-1": 1} {
		calls.Store(0)
		req := mcpgo.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = "mcp_odoo__search_records", map[string]any{"on_behalf_of": who}
		res, err := c.CallTool(t.Context(), req)
		if err != nil || res.IsError != (want == 0) || calls.Load() != want {
			t.Errorf("%s: calls=%d res=%v err=%v", who, calls.Load(), res, err)
		}
		if want == 1 && got.Load() != who {
			t.Errorf("sent on as %v", got.Load())
		}
	}
}
