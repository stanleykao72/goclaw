package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	mcpclient "github.com/mark3labs/mcp-go/client"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// The field types of a small made-up database: an order with lines (one2many),
// tags (many2many), a customer (many2one) and a date.
func fakeFieldLookup(calls *[]string) agyFieldLookup {
	types := map[string]map[string]agyFieldInfo{
		"sale.order": {"order_line": {Type: "one2many", Relation: "sale.order.line"}, "tag_ids": {Type: "many2many", Relation: "crm.tag"},
			"partner_id": {Type: "many2one", Relation: "res.partner"}, "date_order": {Type: "datetime"}, "note": {Type: "text"}},
		"sale.order.line": {"name": {Type: "char"}, "tax_ids": {Type: "many2many", Relation: "account.tax"}, "discount": {Type: "float"}},
	}
	return func(_ context.Context, model string) (map[string]agyFieldInfo, error) {
		if calls != nil {
			*calls = append(*calls, model)
		}
		if t, ok := types[model]; ok {
			return t, nil
		}
		return nil, errors.New("no access")
	}
}

// agyTestWritable lets the tests write every model they use, so that what they
// check is not the list of writable models (see bridge_agy_writable_test.go).
var agyTestWritable = []string{"sale.", "res.", "project.", "crm.", "account.", "stock.", "mail.", "mailing.", "sms.",
	"snailmail.", "whatsapp.", "digest.", "calendar.", "event.", "sign.", "ir.", "irx.", "base.", "auth.",
	"change.", "x.", "x_bot.", "x_botx.", "x_link."}

func agyCtx() context.Context {
	return WithAgyLimits(context.Background(), AgyLimits{WritableModels: agyTestWritable})
}

// write_records and create_records may add, change and link lines, never
// remove them: x2many commands other than 0, 1 and 4 are refused, and so is a
// list of ids, which Odoo takes as command 6.
func TestAgyRecordsOnlyAddChangeOrLink(t *testing.T) {
	lookup := fakeFieldLookup(nil)
	for name, tc := range map[string]struct {
		tool    string
		values  any
		refused bool
	}{
		"create with lines":        {"create_records", map[string]any{"order_line": []any{[]any{0.0, 0.0, map[string]any{"name": "a"}}}}, false},
		"change a line":            {"write_records", map[string]any{"order_line": []any{[]any{1.0, 7.0, map[string]any{"name": "b"}}}}, false},
		"link a tag":               {"write_records", map[string]any{"tag_ids": []any{[]any{4.0, 3.0}}}, false},
		"link, 3 elements":         {"write_records", map[string]any{"tag_ids": []any{[]any{4.0, 3.0, 0.0}}}, false},
		"several, as JSON text":    {"create_records", `[{"order_line": [[0, 0, {"name": "a"}]]}, {"note": "x"}]`, false},
		"empty list":               {"write_records", map[string]any{"tag_ids": []any{}}, false},
		"strings":                  {"write_records", map[string]any{"note": []any{"a", "b"}}, false},
		"delete a line":            {"write_records", map[string]any{"order_line": []any{[]any{2.0, 7.0}}}, true},
		"delete, 2.0 as text JSON": {"write_records", `{"order_line": [[2, 7, 0]]}`, true},
		"unlink":                   {"write_records", map[string]any{"tag_ids": []any{[]any{3.0, 3.0}}}, true},
		"clear":                    {"write_records", map[string]any{"tag_ids": []any{[]any{5.0}}}, true},
		"set":                      {"write_records", map[string]any{"tag_ids": []any{[]any{6.0, 0.0, []any{1.0}}}}, true},
		"set on create":            {"create_records", map[string]any{"order_line": []any{[]any{6.0, 0.0, []any{1.0}}}}, true},
		"list of ids":              {"write_records", map[string]any{"tag_ids": []any{1.0, 2.0}}, true},
		"list of ids on create":    {"create_records", map[string]any{"tag_ids": []any{1.0}}, true},
		"true for an id":           {"write_records", map[string]any{"tag_ids": []any{true}}, true},
		"delete deep in a create":  {"create_records", map[string]any{"order_line": []any{[]any{0.0, 0.0, map[string]any{"tax_ids": []any{[]any{2.0, 1.0}}}}}}, true},
		"delete deep in a change":  {"write_records", map[string]any{"order_line": []any{[]any{1.0, 7.0, map[string]any{"tax_ids": []any{[]any{5.0}}}}}}, true},
		"command as text":          {"write_records", map[string]any{"tag_ids": []any{[]any{"4", 3.0}}}, true},
		"command false":            {"write_records", map[string]any{"tag_ids": []any{[]any{false, 0.0, map[string]any{}}}}, true},
		"command 4.5":              {"write_records", map[string]any{"tag_ids": []any{[]any{4.5, 3.0}}}, true},
		"command too long":         {"write_records", map[string]any{"tag_ids": []any{[]any{4.0, 3.0, 0.0, 1.0}}}, true},
		"command 0 without vals":   {"create_records", map[string]any{"order_line": []any{[]any{0.0, 0.0, "x"}}}, true},
		"mixed list":               {"write_records", map[string]any{"tag_ids": []any{[]any{4.0, 3.0}, 2.0}}, true},
		"bad JSON":                 {"write_records", `{"order_line": [[2, 7`, true},
		"JSON in JSON":             {"write_records", `"{\"order_line\": [[2, 7]]}"`, true},
		"no values":                {"write_records", nil, true},
		"a list to write":          {"write_records", []any{map[string]any{"note": "x"}}, true},
		"a number":                 {"create_records", 3.0, true},
		"an empty list":            {"create_records", []any{}, true},
	} {
		args := map[string]any{"model": "sale.order", "ids": []any{1.0}, "values": tc.values}
		if why := agyRecordRefusal(agyCtx(), tc.tool, args, lookup); (why != "") != tc.refused {
			t.Errorf("%s: refused=%q, want refused=%v", name, why, tc.refused)
		}
	}
}

// The reason tells the model what it may do instead.
func TestAgyRecordsRefusalSaysWhatToDo(t *testing.T) {
	why := agyRecordRefusal(agyCtx(), "write_records", map[string]any{"model": "sale.order", "ids": []any{1.0},
		"values": map[string]any{"order_line": []any{[]any{2.0, 7.0}}}}, fakeFieldLookup(nil))
	for _, want := range []string{"add", "link", "cannot remove"} {
		if !strings.Contains(why, want) {
			t.Errorf("reason %q does not say %q", why, want)
		}
	}
}

// Clearing a field when changing a record: Odoo takes false or null on a
// one2many or many2many as command 5, so the field's type is looked up and a
// list is refused; so is a field whose type cannot be found.
func TestAgyRecordsClearOnlyWhatIsNoList(t *testing.T) {
	for name, tc := range map[string]struct {
		tool    string
		values  any
		refused bool
		lookups int
	}{
		"clear the lines":           {"write_records", map[string]any{"order_line": false}, true, 1},
		"null the tags":             {"write_records", map[string]any{"tag_ids": nil}, true, 1},
		"clear the customer":        {"write_records", map[string]any{"partner_id": false}, false, 1},
		"clear the date and note":   {"write_records", map[string]any{"date_order": nil, "note": false}, false, 1},
		"unknown field":             {"write_records", map[string]any{"secret_ids": false}, true, 1},
		"clear a line's taxes":      {"write_records", map[string]any{"order_line": []any{[]any{1.0, 7.0, map[string]any{"tax_ids": false}}}}, true, 2},
		"clear a line's discount":   {"write_records", map[string]any{"order_line": []any{[]any{1.0, 7.0, map[string]any{"discount": false}}}}, false, 2},
		"no false, a list":          {"write_records", map[string]any{"note": "x", "tag_ids": []any{[]any{4.0, 1.0}}}, false, 1},
		"create, no lookup":         {"create_records", map[string]any{"order_line": false, "partner_id": false}, false, 0},
		"create with a change":      {"create_records", map[string]any{"order_line": []any{[]any{1.0, 7.0, map[string]any{"tax_ids": false}}}}, true, 2},
		"lookup once for two lines": {"write_records", map[string]any{"partner_id": false, "note": nil}, false, 1},
	} {
		var calls []string
		args := map[string]any{"model": "sale.order", "ids": []any{1.0}, "values": tc.values}
		why := agyRecordRefusal(agyCtx(), tc.tool, args, fakeFieldLookup(&calls))
		if (why != "") != tc.refused {
			t.Errorf("%s: refused=%q, want refused=%v", name, why, tc.refused)
		}
		if len(calls) != tc.lookups {
			t.Errorf("%s: looked up %v, want %d", name, calls, tc.lookups)
		}
	}
	// The lookup fails: refused.
	failing := func(context.Context, string) (map[string]agyFieldInfo, error) { return nil, errors.New("timeout") }
	if agyRecordRefusal(agyCtx(), "write_records", map[string]any{"model": "sale.order", "ids": []any{1.0},
		"values": map[string]any{"partner_id": false}}, failing) == "" {
		t.Error("a failed lookup was accepted")
	}
	if agyRecordRefusal(agyCtx(), "write_records", map[string]any{"model": "sale.order", "ids": []any{1.0},
		"values": map[string]any{"partner_id": false}}, nil) == "" {
		t.Error("no lookup was accepted")
	}
}

// Users, rights, schedules and server actions are not changed through the
// general tools, whatever the name looks like.
func TestAgyRecordsRefuseSensitiveModels(t *testing.T) {
	for _, model := range []string{"res.users", "res.users.apikeys", "res.users.settings", "res.groups", "res.groups.privilege",
		"ir.cron", "ir.actions.server", "ir.rule", "ir.model.access", "ir.config_parameter", "ir.attachment", "ir.ui.view",
		"base.automation", "auth.oauth.provider", "change.password.wizard", "change.password.user",
		"Res.Users", " res.users", "res.users ", "res..users", "", "ir", "res.users\x00"} {
		for _, tool := range []string{"create_records", "write_records"} {
			if agyRecordRefusal(agyCtx(), tool, map[string]any{"model": model, "ids": []any{1.0}, "values": map[string]any{"name": "x"}}, fakeFieldLookup(nil)) == "" {
				t.Errorf("%s on %q was accepted", tool, model)
			}
		}
	}
	for _, model := range []string{"sale.order", "res.partner", "project.task", "res.usersx", "res.groupsx", "irx.cron",
		"project.milestone", "account.analytic.line"} {
		if why := agyRecordRefusal(agyCtx(), "create_records", map[string]any{"model": model, "values": map[string]any{"name": "x"}}, fakeFieldLookup(nil)); why != "" {
			t.Errorf("%s: %s", model, why)
		}
	}
	for _, model := range []any{nil, 3.0, []any{"sale.order"}} {
		if agyRecordRefusal(agyCtx(), "create_records", map[string]any{"model": model, "values": map[string]any{"name": "x"}}, fakeFieldLookup(nil)) == "" {
			t.Errorf("model %v was accepted", model)
		}
	}
}

// Models of other modules are kept from agy by the configuration, in the same
// form: an entry ending in "." is a prefix. They are refused as records and as
// lines.
func TestAgyRecordsRefuseConfiguredModels(t *testing.T) {
	ctx := WithAgyLimits(context.Background(), AgyLimits{SensitiveModels: []string{"x_bot.", "x_link.main"}, WritableModels: agyTestWritable})
	lookup := func(_ context.Context, model string) (map[string]agyFieldInfo, error) {
		if model == "res.partner" {
			return map[string]agyFieldInfo{"link_ids": {Type: "one2many", Relation: "x_link.main.line"}}, nil
		}
		return nil, errors.New("no access")
	}
	for _, model := range []string{"x_bot.config", "x_bot.directory", "x_link.main", "x_link.main.line"} {
		if agyRecordRefusal(ctx, "create_records", map[string]any{"model": model, "values": map[string]any{"name": "x"}}, lookup) == "" {
			t.Errorf("%s was accepted", model)
		}
		if agyRecordRefusal(ctx, "upload_attachment", map[string]any{"model": model, "id": 1.0}, lookup) == "" {
			t.Errorf("a file for %s was accepted", model)
		}
		if agyRecordRefusal(agyCtx(), "create_records", map[string]any{"model": model, "values": map[string]any{"name": "x"}}, lookup) != "" {
			t.Errorf("%s was refused without the configuration", model)
		}
	}
	if agyRecordRefusal(ctx, "write_records", map[string]any{"model": "res.partner", "ids": []any{1.0},
		"values": map[string]any{"link_ids": []any{[]any{0.0, 0.0, map[string]any{"name": "x"}}}}}, lookup) == "" {
		t.Error("a line of a configured model was made")
	}
	// Command 4 on a one2many writes the line.
	if agyRecordRefusal(ctx, "write_records", map[string]any{"model": "res.partner", "ids": []any{1.0},
		"values": map[string]any{"link_ids": []any{[]any{4.0, 1.0}}}}, lookup) == "" {
		t.Error("a line of a configured model was moved onto a record")
	}
	if why := agyRecordRefusal(ctx, "create_records", map[string]any{"model": "x_botx.config", "values": map[string]any{"name": "x"}}, lookup); why != "" {
		t.Errorf("x_botx.config: %s", why)
	}
}

// A tool the configuration allows that is neither a reading nor a writing tool
// acts as the connection's account; the gateway says so when it starts.
func TestAgyAllowedOutsideLists(t *testing.T) {
	got := AgyAllowedOutsideLists(AgyLimits{ExternalTools: map[string]config.AgyMCPToolRules{
		"odoo":  {Allow: []string{"search_records", "create_records", "my_report", "my_session", "unlink_records"}},
		"other": {Allow: []string{"my_tool"}, Deny: []string{"x"}},
	}})
	if want := []string{"odoo/my_report", "odoo/my_session", "other/my_tool"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := AgyAllowedOutsideLists(AgyLimits{}); len(got) != 0 {
		t.Errorf("nothing allowed: %v", got)
	}
}

// Other tools and other callers are not affected.
func TestAgyRecordsOnlyForAgyAndRecordTools(t *testing.T) {
	bad := map[string]any{"model": "res.users", "ids": []any{1.0}, "values": map[string]any{"groups_id": []any{[]any{2.0, 1.0}}}}
	if why := agyRecordRefusal(context.Background(), "write_records", bad, nil); why != "" {
		t.Errorf("not agy: %s", why)
	}
	for _, tool := range []string{"search_records", "my_log", "my_chart"} {
		if why := agyRecordRefusal(agyCtx(), tool, bad, nil); why != "" {
			t.Errorf("%s: %s", tool, why)
		}
	}
}

// Whose rights a write runs with: on a connection with a shared account the
// gateway names the person of the conversation, whatever the model wrote; with
// nobody verified nothing is written. A connection with the person's own
// credentials already is that person.
func TestAgyWritesAsTheVerifiedSender(t *testing.T) {
	limits := AgyLimits{ExtraWriteTools: []string{"my_log", "my_chart"}, ExtraPartnerTools: []string{"my_progress", "my_photo"}}
	verified := func(channelType, sender string) context.Context {
		ctx := tools.WithBridgeSenderVerified(WithAgyLimits(context.Background(), limits))
		return store.WithSenderID(tools.WithToolChannelType(ctx, channelType), sender)
	}
	unverified := store.WithSenderID(tools.WithToolChannelType(WithAgyLimits(context.Background(), limits), "lineworks"), "u-1")
	for name, tc := range map[string]struct {
		ctx      context.Context
		tool     string
		personal bool
		args     map[string]any
		want     map[string]any // nil: refused
	}{
		"filled in": {verified("lineworks", "u-1"), "my_log", false, map[string]any{"project_id": 1.0},
			map[string]any{"project_id": 1.0, "on_behalf_of": "lineworks:u-1"}},
		"overwritten": {verified("lineworks", "u-1"), "write_records", false, map[string]any{"on_behalf_of": "lineworks:u-2"},
			map[string]any{"on_behalf_of": "lineworks:u-1"}},
		"partner taken out": {verified("lineworks", "u-1"), "my_chart", false, map[string]any{"on_behalf_of_partner": "lineworks:u-1"},
			map[string]any{"on_behalf_of": "lineworks:u-1"}},
		"vendor tool as partner": {verified("lineworks", "u-1"), "my_progress", false, map[string]any{"on_behalf_of": "lineworks:u-1", "task_id": 3.0},
			map[string]any{"on_behalf_of_partner": "lineworks:u-1", "task_id": 3.0}},
		"unverified":        {unverified, "my_log", false, map[string]any{}, nil},
		"no sender":         {verified("lineworks", ""), "my_log", false, map[string]any{}, nil},
		"no channel":        {verified("", "u-1"), "my_photo", false, map[string]any{}, nil},
		"own credentials":   {unverified, "write_records", true, map[string]any{"model": "x"}, map[string]any{"model": "x"}},
		"a read, unchanged": {unverified, "search_records", false, map[string]any{"on_behalf_of": "lineworks:u-2"}, map[string]any{"on_behalf_of": "lineworks:u-2"}},
		"not agy":           {context.Background(), "write_records", false, map[string]any{"model": "x"}, map[string]any{"model": "x"}},
	} {
		got, why := agyWriteIdentity(tc.ctx, tc.tool, tc.personal, tc.args)
		if tc.want == nil {
			if why == "" {
				t.Errorf("%s: accepted %v", name, got)
			}
			continue
		}
		if why != "" || len(got) != len(tc.want) {
			t.Errorf("%s: got %v %q, want %v", name, got, why, tc.want)
			continue
		}
		for k, v := range tc.want {
			if got[k] != v {
				t.Errorf("%s: %s=%v, want %v", name, k, got[k], v)
			}
		}
	}
	// The caller's arguments are not changed.
	args := map[string]any{"on_behalf_of": "lineworks:u-2"}
	_, _ = agyWriteIdentity(verified("lineworks", "u-1"), "write_records", false, args)
	if args["on_behalf_of"] != "lineworks:u-2" {
		t.Error("the caller's arguments were changed")
	}
}

// Only a connection that authenticates with the person's own key is theirs.
func TestBridgeToolPersonalCredential(t *testing.T) {
	for name, tc := range map[string]struct {
		uc    *store.MCPUserCredentials
		oauth bool
		want  bool
	}{
		"api key":              {&store.MCPUserCredentials{APIKey: "k"}, false, true},
		"authorization header": {&store.MCPUserCredentials{Headers: map[string]string{"Authorization": "Bearer k"}}, false, true},
		"other header only":    {&store.MCPUserCredentials{Headers: map[string]string{"X-Db": "d"}}, false, false},
		"environment only":     {&store.MCPUserCredentials{Env: map[string]string{"KEY": "k"}}, false, false},
		"oauth":                {nil, true, true},
		"nothing":              {nil, false, false},
	} {
		if got := personalCredential(tc.uc, tc.oauth); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// Through the bridge: the gateway names the person, looks up field types with
// the same connection, and a refused write does not reach the server.
func TestBridgeAgyWriteRecords(t *testing.T) {
	var mu sync.Mutex
	var writes []map[string]any
	var lookups []map[string]any
	s := mcpserver.NewMCPServer("odoo", "1")
	s.AddTool(mcpgo.NewTool("write_records"), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		mu.Lock()
		writes = append(writes, req.GetArguments())
		mu.Unlock()
		return mcpgo.NewToolResultText("[]"), nil
	})
	s.AddTool(mcpgo.NewTool("get_model_fields"), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		mu.Lock()
		lookups = append(lookups, req.GetArguments())
		mu.Unlock()
		if req.GetArguments()["model"] != "sale.order" {
			return mcpgo.NewToolResultError("Model not accessible"), nil
		}
		return mcpgo.NewToolResultText(`{"order_line": {"type": "one2many", "relation": "sale.order.line"}, "partner_id": {"type": "many2one", "relation": "res.partner"}, "note": {"type": "text", "relation": null}}`), nil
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
		ctx = store.WithSenderID(tools.WithToolChannelType(tools.WithBridgeSenderVerified(ctx), "lineworks"), "u-1")
		bridge.ServeHTTP(w, r.WithContext(WithAgyLimits(ctx, AgyLimits{ExternalServers: []string{"odoo"}, WritableModels: agyTestWritable})))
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
	call := func(model string, values map[string]any) bool {
		req := mcpgo.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = "mcp_odoo__write_records", map[string]any{"model": model, "ids": []any{1}, "values": values}
		res, err := c.CallTool(t.Context(), req)
		return err == nil && !res.IsError
	}
	for name, tc := range map[string]struct {
		model  string
		values map[string]any
		ok     bool
	}{
		"clear the customer": {"sale.order", map[string]any{"partner_id": false}, true},
		"clear the lines":    {"sale.order", map[string]any{"order_line": false}, false},
		"delete a line":      {"sale.order", map[string]any{"order_line": []any{[]any{2, 7}}}, false},
		"lookup refused":     {"stock.picking", map[string]any{"note": false}, false},
		"a user":             {"res.users", map[string]any{"name": "x"}, false},
	} {
		mu.Lock()
		writes, lookups = nil, nil
		mu.Unlock()
		if got := call(tc.model, tc.values); got != tc.ok {
			t.Errorf("%s: ok=%v, want %v", name, got, tc.ok)
		}
		mu.Lock()
		if (len(writes) == 1) != tc.ok {
			t.Errorf("%s: %d writes reached the server", name, len(writes))
		}
		if tc.ok && writes[0]["on_behalf_of"] != "lineworks:u-1" {
			t.Errorf("%s: written as %v", name, writes[0]["on_behalf_of"])
		}
		for _, l := range lookups {
			if l["on_behalf_of"] != "lineworks:u-1" {
				t.Errorf("%s: looked up as %v", name, l["on_behalf_of"])
			}
		}
		mu.Unlock()
	}
}

// upload_attachment takes any model as well: a file is not attached to users,
// rights, schedules, server actions or what is sent out.
func TestAgyAttachmentRefusesSensitiveModels(t *testing.T) {
	for _, model := range []any{"res.users", "ir.cron", "base.automation", "mail.mail", "sms.sms", "Res.Users", "", nil, 3.0} {
		args := map[string]any{"model": model, "id": 1.0, "filename": "a.txt", "content": "YQ=="}
		if agyRecordRefusal(agyCtx(), "upload_attachment", args, nil) == "" {
			t.Errorf("an attachment to %v was accepted", model)
		}
	}
	for _, model := range []string{"project.task", "project.milestone", "res.partner"} {
		args := map[string]any{"model": model, "id": 1.0, "filename": "a.txt", "content": "YQ=="}
		if why := agyRecordRefusal(agyCtx(), "upload_attachment", args, nil); why != "" {
			t.Errorf("%s: %s", model, why)
		}
	}
	if why := agyRecordRefusal(context.Background(), "upload_attachment", map[string]any{"model": "res.users"}, nil); why != "" {
		t.Errorf("not agy: %s", why)
	}
}
