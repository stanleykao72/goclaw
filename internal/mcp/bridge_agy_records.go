package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// bridge_agy_records.go: what agy may write to an Odoo MCP server (decision
// 1120). agy adds and changes records without asking, but never deletes them,
// and the gateway, not the model, says whose rights a write runs with. All of
// it is decided here from the arguments; what cannot be decided is refused.

// agyRecordTools take any model and any values.
var agyRecordTools = []string{"create_records", "write_records"}

// agySensitiveModels are models of users, rights, schedules, server actions and
// the identity of chat accounts, as found in the Odoo MCP server and the modules
// it works with. An entry ending in "." is a prefix; any other is the model
// itself and the models named after it ("res.users" and "res.users.apikeys").
//   - users and their keys and passwords: res.users, auth., change.password.
//   - rights: res.groups, ir.model.access, ir.rule (ir.), mcp. (MCP access,
//     profiles, OAuth clients and tokens)
//   - schedules and server actions: ir.cron, ir.actions (ir.), base.automation,
//     sync. (projects of code it runs, their triggers and secrets)
//   - chat account identity: openclaw. (channel identities), sync.link (the
//     binding of a chat account to a user), lineworks. (bot, directory, keys)
var agySensitiveModels = []string{"res.users", "res.groups", "ir.", "base.automation", "mcp.", "openclaw.",
	"sync.", "lineworks.", "auth.", "change.password."}

var odooModelName = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+)+$`)

func agySensitiveModel(model string) bool {
	for _, m := range agySensitiveModels {
		if strings.HasSuffix(m, ".") && strings.HasPrefix(model, m) || model == m || strings.HasPrefix(model, m+".") {
			return true
		}
	}
	return false
}

// agyFieldInfo is what the server says of a field.
type agyFieldInfo struct{ Type, Relation string }

// agyFieldLookup gets the fields of a model from the server.
type agyFieldLookup func(ctx context.Context, model string) (map[string]agyFieldInfo, error)

const agyNoRemoving = "values: lines and tags can only be added (command 0), changed (1) or linked (4); this assistant cannot remove them " +
	"(commands 2, 3, 5 and 6, a plain list of ids, or false or null on such a field). Do not try another way; tell the user what is left to do by hand"

// agyRecordRefusal returns why a call of create_records, write_records or
// upload_attachment from agy is refused, "" when it is not. All three take any
// model: a sensitive one is refused. Odoo deletes lines on x2many commands 2, 3, 5
// and 6 (3, 5 and 6 when a one2many's lines go with their record), on a plain
// list of ids (taken as 6) and, when a record is changed, on false or null (taken
// as 5): the type of a field is looked up for those.
func agyRecordRefusal(ctx context.Context, tool string, args map[string]any, lookup agyFieldLookup) string {
	if _, agy := ctx.Value(agyLimitsKey{}).(AgyLimits); !agy || !slices.Contains(agyRecordTools, tool) && tool != "upload_attachment" {
		return ""
	}
	model, _ := args["model"].(string)
	if !odooModelName.MatchString(model) {
		return "model: give the technical name of one model, such as sale.order"
	}
	if agySensitiveModel(model) {
		return "model " + model + ": users, rights, schedules, server actions and chat account identities cannot be changed by this assistant; tell the user"
	}
	if tool == "upload_attachment" {
		return "" // a file for a record of model; no values
	}
	values := args["values"]
	if s, isText := values.(string); isText {
		if err := json.Unmarshal([]byte(s), &values); err != nil {
			return "values: not valid JSON"
		}
	}
	var all []map[string]any
	switch v := values.(type) {
	case map[string]any:
		all = []map[string]any{v}
	case []any:
		if tool == "write_records" || len(v) == 0 {
			return "values: give one object of fields and values"
		}
		for _, one := range v {
			m, ok := one.(map[string]any)
			if !ok {
				return "values: give objects of fields and values"
			}
			all = append(all, m)
		}
	default:
		return "values: give an object of fields and values"
	}
	c := agyValuesCheck{ctx: ctx, lookup: lookup, fields: map[string]map[string]agyFieldInfo{}}
	for _, vals := range all {
		if why := c.record(func() (string, error) { return model, nil }, vals, tool == "write_records"); why != "" {
			return why
		}
	}
	return ""
}

// agyValuesCheck walks the values of a call. The fields it looks up are kept for
// this call only: a type kept longer could be out of date.
type agyValuesCheck struct {
	ctx    context.Context
	lookup agyFieldLookup
	fields map[string]map[string]agyFieldInfo
}

func (c *agyValuesCheck) fieldsOf(model func() (string, error)) (map[string]agyFieldInfo, error) {
	name, err := model()
	if err != nil {
		return nil, err
	}
	if f, ok := c.fields[name]; ok {
		return f, nil
	}
	if c.lookup == nil {
		return nil, errors.New("no lookup")
	}
	f, err := c.lookup(c.ctx, name)
	if err != nil {
		return nil, err
	}
	c.fields[name] = f
	return f, nil
}

// record checks the values of one record of model. change: the record exists,
// so false or null on a list field deletes its lines.
func (c *agyValuesCheck) record(model func() (string, error), vals map[string]any, change bool) string {
	for _, field := range slices.Sorted(maps.Keys(vals)) {
		v := vals[field]
		// The model of a field's lines, looked up only when needed.
		lines := func() (string, error) {
			f, err := c.fieldsOf(model)
			if err != nil {
				return "", err
			}
			if r := f[field].Relation; r != "" {
				return r, nil
			}
			return "", errors.New("not a list field")
		}
		switch x := v.(type) {
		case nil, bool:
			if b, _ := x.(bool); b || !change {
				continue
			}
			f, err := c.fieldsOf(model)
			if err != nil {
				return "values." + field + ": could not look up the field types, so false or null cannot be written here"
			}
			info, known := f[field]
			if !known {
				return "values." + field + ": no such field, so false or null cannot be written here"
			}
			if info.Type == "one2many" || info.Type == "many2many" {
				return agyNoRemoving
			}
		case []any:
			if why := c.list(field, x, lines); why != "" {
				return why
			}
		}
	}
	return ""
}

// list checks a list given for a field: x2many commands, or anything else that is
// not a list of ids.
func (c *agyValuesCheck) list(field string, x []any, lines func() (string, error)) string {
	if len(x) == 0 {
		return ""
	}
	if _, commands := x[0].([]any); !commands {
		switch x[0].(type) {
		case string, map[string]any:
			return "" // not ids: Odoo does not take it as command 6
		}
		return agyNoRemoving
	}
	for _, item := range x {
		cmd, ok := item.([]any)
		if !ok || len(cmd) < 2 || len(cmd) > 3 {
			return "values." + field + ": each command is a list of 2 or 3 items"
		}
		code, isNumber := cmd[0].(float64)
		if !isNumber || (code != 0 && code != 1 && code != 4) {
			return agyNoRemoving
		}
		if code == 4 {
			continue
		}
		nested, ok := func() (map[string]any, bool) {
			if len(cmd) != 3 {
				return nil, false
			}
			m, ok := cmd[2].(map[string]any)
			return m, ok
		}()
		if !ok {
			return "values." + field + ": commands 0 and 1 need an object of values"
		}
		// Command 1 changes an existing line; 0 makes a new one.
		if why := c.record(lines, nested, code == 1); why != "" {
			return why
		}
	}
	return ""
}

// agyPartnerTools act for a supplier: the server takes the person as
// on_behalf_of_partner for them.
var agyPartnerTools = []string{"report_task_progress", "upload_task_photo"}

// agyWriteIdentity returns the arguments of a writing tool from agy with the
// person of the conversation named by the gateway, or why the call is refused.
// personal: the connection uses the person's own credentials, so the server
// already acts as them and nothing is added. Otherwise the connection's account
// acts for whoever is named, and the person must have been verified.
func agyWriteIdentity(ctx context.Context, tool string, personal bool, args map[string]any) (map[string]any, string) {
	if _, agy := ctx.Value(agyLimitsKey{}).(AgyLimits); !agy || !slices.Contains(agyWritingTools, tool) || personal {
		return args, ""
	}
	channel, sender := tools.ToolChannelTypeFromCtx(ctx), store.SenderIDFromContext(ctx)
	if !tools.BridgeSenderVerifiedFromCtx(ctx) || channel == "" || sender == "" {
		return nil, "nothing is written to Odoo here without the verified person of this conversation; tell the user that it cannot be done"
	}
	out := maps.Clone(args)
	if out == nil {
		out = map[string]any{}
	}
	delete(out, "on_behalf_of")
	delete(out, "on_behalf_of_partner")
	if slices.Contains(agyPartnerTools, tool) {
		out["on_behalf_of_partner"] = channel + ":" + sender
	} else {
		out["on_behalf_of"] = channel + ":" + sender
	}
	return out, ""
}

// personalCredential reports whether a per-user connection authenticates with the
// person's own key. Other per-user settings (a header or environment value only)
// leave the server-level key in place, so the connection is not theirs.
func personalCredential(uc *store.MCPUserCredentials, oauth bool) bool {
	return oauth || uc != nil && (uc.APIKey != "" || uc.Headers["Authorization"] != "")
}

// fieldLookup asks the server of bt, as whoever args name, for the fields of a
// model.
func (t *BridgeTool) fieldLookup(args map[string]any) agyFieldLookup {
	return func(ctx context.Context, model string) (map[string]agyFieldInfo, error) {
		client := t.clientPtr.Load()
		if client == nil || !t.connected.Load() {
			return nil, errors.New("not connected")
		}
		ctx, cancel := context.WithTimeout(ctx, time.Duration(t.timeoutSec)*time.Second)
		defer cancel()
		req := mcpgo.CallToolRequest{}
		req.Params.Name = "get_model_fields"
		req.Params.Arguments = map[string]any{"model": model}
		for _, k := range []string{"on_behalf_of", "on_behalf_of_partner"} {
			if v, ok := args[k]; ok {
				req.Params.Arguments.(map[string]any)[k] = v
			}
		}
		res, err := client.CallTool(ctx, req)
		if err != nil {
			return nil, err
		}
		if res.IsError || len(res.Content) == 0 {
			return nil, errors.New("refused")
		}
		text, ok := res.Content[0].(mcpgo.TextContent)
		if !ok {
			return nil, errors.New("not text")
		}
		var raw map[string]struct {
			Type     string `json:"type"`
			Relation any    `json:"relation"`
		}
		if err := json.Unmarshal([]byte(text.Text), &raw); err != nil {
			return nil, err
		}
		out := make(map[string]agyFieldInfo, len(raw))
		for name, f := range raw {
			rel, _ := f.Relation.(string)
			out[name] = agyFieldInfo{Type: f.Type, Relation: rel}
		}
		return out, nil
	}
}
