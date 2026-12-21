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

// bridge_agy_records.go: what agy may write to an Odoo MCP server. agy adds and
// changes records without asking, but never deletes them, and the gateway, not
// the model, says whose rights a write runs with. All of it is decided here from
// the arguments and the field types the server gives; what cannot be decided is
// refused.

// agyRecordTools take any model and any values.
var agyRecordTools = []string{"create_records", "write_records"}

// agySensitiveModels are the models of standard Odoo that agy may not add to or
// change, directly or through the lines of another record. An entry ending in "."
// is a prefix; any other is the model itself and the models named after it
// ("res.users" and "res.users.apikeys"). Models of other modules are added by the
// configuration (providers.agy_cli.sensitive_models).
//   - users and their keys and passwords: res.users, auth., change.password.
//   - rights: res.groups, ir.model.access, ir.rule (ir.)
//   - schedules and server actions: ir.cron, ir.actions (ir.), base.automation
//   - what is sent out, by a scheduled run once the record is there or by its
//     wizard: mail.mail, mail.compose.message, mail.scheduled.message,
//     mail.message.schedule, sms., snailmail., whatsapp., mailing.mailing,
//     digest.digest
//   - messages (mail.message): one on a channel can be passed on to the chat
//     the channel is linked to; notes are added by message_post, which agy
//     does not get anyway
//   - followers (mail.followers), who are mailed what is posted on a record
//     later, and mail templates (mail.template), the text of mails sent
//     automatically
//   - records whose making or changing mails people outside: calendar.event
//     (invitations to its attendees), event.registration (the event's mails to
//     the registrant), sign.request (requests to sign)
var agySensitiveModels = []string{"res.users", "res.groups", "ir.", "base.automation", "auth.", "change.password.",
	"mail.mail", "mail.compose.message", "mail.scheduled.message", "mail.message.schedule",
	"sms.", "snailmail.", "whatsapp.", "mailing.mailing", "digest.digest",
	"calendar.event", "calendar.attendee", "event.registration", "sign.request", "mail.message",
	"mail.followers", "mail.template"}

var odooModelName = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+)+$`)

// agySensitiveModel reports whether model is in agySensitiveModels or extra.
func agySensitiveModel(model string, extra []string) bool {
	return agyModelListed(model, slices.Concat(agySensitiveModels, extra))
}

// agyModelListed reports whether model is in list: an entry ending in "." is a
// prefix; any other is the model itself and the models named after it.
func agyModelListed(model string, list []string) bool {
	for _, m := range list {
		if strings.HasSuffix(m, ".") && strings.HasPrefix(model, m) || model == m || strings.HasPrefix(model, m+".") {
			return true
		}
	}
	return false
}

// agyModelRefusal returns why records of model are not written by agy, "" when
// they may be: the model must be listed as writable and not be sensitive. A
// writable entry is that model only, or a prefix when it ends in ".": a list
// meant to be narrow does not take in the models named after one.
func agyModelRefusal(model string, writable, sensitive []string) string {
	if agySensitiveModel(model, sensitive) {
		return agySensitiveRefusal(model)
	}
	if !slices.ContainsFunc(writable, func(m string) bool { return m == model || strings.HasSuffix(m, ".") && strings.HasPrefix(model, m) }) {
		return "model " + model + ": not among the models this assistant may write (providers.agy_cli.writable_models); tell the user"
	}
	return ""
}

func agySensitiveRefusal(model string) string {
	return "model " + model + ": users, rights, schedules, server actions, chat account identities and what is sent out " +
		"cannot be added to or changed by this assistant; tell the user"
}

// agyFieldInfo is what the server says of a field.
type agyFieldInfo struct{ Type, Relation string }

// agyFieldLookup gets the fields of a model from the server.
type agyFieldLookup func(ctx context.Context, model string) (map[string]agyFieldInfo, error)

const agyNoRemoving = "values: lines and tags can only be added (command 0), changed (1) or linked (4); this assistant cannot remove them " +
	"(commands 2, 3, 5 and 6, a plain list of ids, or false or null on such a field). Do not try another way; tell the user what is left to do by hand"

// agyRecordRefusal returns why a call of create_records, write_records or
// upload_attachment from agy is refused, "" when it is not. All three take any
// model: a sensitive one is refused, and so are lines of a sensitive model.
// Odoo deletes lines on x2many commands 2, 3, 5 and 6 (3, 5 and 6 when a
// one2many's lines go with their record), on a list that is not of commands
// (taken as 6, whatever it holds) and, when a record is changed, on false or null
// (taken as 5). So the type of every field given a list, or false or null on a
// change, is looked up.
func agyRecordRefusal(ctx context.Context, tool string, args map[string]any, lookup agyFieldLookup) string {
	limits, agy := ctx.Value(agyLimitsKey{}).(AgyLimits)
	if !agy || !slices.Contains(agyRecordTools, tool) && tool != "upload_attachment" {
		return ""
	}
	model, _ := args["model"].(string)
	if !odooModelName.MatchString(model) {
		return "model: give the technical name of one model, such as sale.order"
	}
	if why := agyModelRefusal(model, limits.WritableModels, limits.SensitiveModels); why != "" {
		return why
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
	c := agyValuesCheck{ctx: ctx, lookup: lookup, writable: limits.WritableModels, sensitive: limits.SensitiveModels,
		fields: map[string]map[string]agyFieldInfo{}}
	for _, vals := range all {
		if why := c.record(model, vals, tool == "write_records"); why != "" {
			return why
		}
	}
	return ""
}

// agyValuesCheck walks the values of a call. The fields it looks up are kept for
// this call only: a type kept longer could be out of date.
type agyValuesCheck struct {
	ctx       context.Context
	lookup    agyFieldLookup
	writable  []string
	sensitive []string
	fields    map[string]map[string]agyFieldInfo
}

func (c *agyValuesCheck) fieldsOf(model string) (map[string]agyFieldInfo, error) {
	if f, ok := c.fields[model]; ok {
		return f, nil
	}
	if c.lookup == nil {
		return nil, errors.New("no lookup")
	}
	f, err := c.lookup(c.ctx, model)
	if err != nil {
		return nil, err
	}
	c.fields[model] = f
	return f, nil
}

// field returns what the server says of field of model, or why it cannot be
// written as what.
func (c *agyValuesCheck) field(model, field, what string) (agyFieldInfo, string) {
	f, err := c.fieldsOf(model)
	if err != nil {
		return agyFieldInfo{}, "values." + field + ": could not look up the field types, so " + what + " cannot be written here"
	}
	info, known := f[field]
	if !known || info.Type == "" {
		return agyFieldInfo{}, "values." + field + ": no such field, so " + what + " cannot be written here"
	}
	return info, ""
}

func isX2many(info agyFieldInfo) bool { return info.Type == "one2many" || info.Type == "many2many" }

// record checks the values of one record of model. change: the record exists,
// so false or null on a list field deletes its lines.
func (c *agyValuesCheck) record(model string, vals map[string]any, change bool) string {
	for _, field := range slices.Sorted(maps.Keys(vals)) {
		switch x := vals[field].(type) {
		case nil, bool:
			if b, _ := x.(bool); b || !change {
				continue
			}
			info, why := c.field(model, field, "false or null")
			if why != "" {
				return why
			}
			if isX2many(info) {
				return agyNoRemoving
			}
		case []any:
			if len(x) == 0 {
				continue
			}
			info, why := c.field(model, field, "a list")
			if why != "" {
				return why
			}
			if !isX2many(info) {
				continue // the value of some other kind of field
			}
			if info.Relation == "" {
				return "values." + field + ": the server does not say what its lines are"
			}
			if why := c.commands(field, info, x); why != "" {
				return why
			}
		}
	}
	return ""
}

// commands checks the x2many commands given for field, whose lines are of
// info.Relation. A list that is not of commands is taken by Odoo as command 6.
// Lines are made or changed (commands 0 and 1) only of a model agy may write.
// Command 4 on a one2many writes the line (it moves it onto the record), so
// the same holds; on a many2many it only links, and is refused only for rights,
// so a person can be assigned and a file linked.
func (c *agyValuesCheck) commands(field string, info agyFieldInfo, x []any) string {
	model := info.Relation
	if _, commands := x[0].([]any); !commands {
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
		if code == 4 && info.Type == "many2many" {
			if model == "res.groups" || strings.HasPrefix(model, "res.groups.") {
				return agySensitiveRefusal(model)
			}
			continue
		}
		if why := agyModelRefusal(model, c.writable, c.sensitive); why != "" {
			return why
		}
		if code == 4 {
			continue
		}
		var nested map[string]any
		if len(cmd) == 3 {
			nested, _ = cmd[2].(map[string]any)
		}
		if nested == nil {
			return "values." + field + ": commands 0 and 1 need an object of values"
		}
		// Command 1 changes an existing line; 0 makes a new one.
		if why := c.record(model, nested, code == 1); why != "" {
			return why
		}
	}
	return ""
}

// agyWriteIdentity returns the arguments of a writing tool from agy with the
// person of the conversation named by the gateway, or why the call is refused.
// personal: the connection uses the person's own credentials, so the server
// already acts as them and nothing is added. Otherwise the connection's account
// acts for whoever is named, and the person must have been verified.
func agyWriteIdentity(ctx context.Context, tool string, personal bool, args map[string]any) (map[string]any, string) {
	l, agy := ctx.Value(agyLimitsKey{}).(AgyLimits)
	if !agy || !l.writes(tool) || personal {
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
	if slices.Contains(l.ExtraPartnerTools, tool) {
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
