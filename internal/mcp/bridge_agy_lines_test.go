package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/config"
)

// The field types of a made-up database where lines lead to sensitive models:
// a contact's users, an order line's approvers, a project's tags and a tag's
// rights.
func linesFieldLookup(_ context.Context, model string) (map[string]agyFieldInfo, error) {
	types := map[string]map[string]agyFieldInfo{
		"res.partner": {"name": {Type: "char"}, "user_ids": {Type: "one2many", Relation: "res.users"},
			"category_id": {Type: "many2many", Relation: "res.partner.category"}},
		"res.partner.category": {"name": {Type: "char"}},
		"sale.order": {"order_line": {Type: "one2many", Relation: "sale.order.line"}, "tag_ids": {Type: "many2many", Relation: "crm.tag"},
			"note": {Type: "text"}, "tags_text": {Type: "json"}, "untyped": {}},
		"sale.order.line": {"name": {Type: "char"}, "approver_ids": {Type: "many2many", Relation: "res.users"},
			"task_ids": {Type: "one2many", Relation: "project.task"}},
		"crm.tag":      {"name": {Type: "char"}},
		"project.task": {"name": {Type: "char"}, "tag_ids": {Type: "many2many", Relation: "project.tags"}},
		"project.tags": {"name": {Type: "char"}, "group_ids": {Type: "many2many", Relation: "res.groups"}},
	}
	if t, ok := types[model]; ok {
		return t, nil
	}
	return nil, errors.New("no access")
}

// Odoo takes any list for an x2many field that is not a list of commands as
// command 6, whatever its items are, and so replaces the lines: refused. On a
// field of another kind a list is a value like any other.
func TestAgyRecordsListOfAnythingOnLines(t *testing.T) {
	for name, tc := range map[string]struct {
		model, tool string
		values      map[string]any
		refused     bool
	}{
		"strings for tags":         {"sale.order", "write_records", map[string]any{"tag_ids": []any{"1"}}, true},
		"strings for lines":        {"sale.order", "write_records", map[string]any{"order_line": []any{"999"}}, true},
		"strings on create":        {"sale.order", "create_records", map[string]any{"tag_ids": []any{"1", "2"}}, true},
		"objects for lines":        {"sale.order", "write_records", map[string]any{"order_line": []any{map[string]any{"id": 1.0}}}, true},
		"numbers for tags":         {"sale.order", "write_records", map[string]any{"tag_ids": []any{1.0}}, true},
		"strings deep":             {"sale.order", "create_records", map[string]any{"order_line": []any{[]any{0.0, 0.0, map[string]any{"task_ids": []any{"5"}}}}}, true},
		"strings on a text field":  {"sale.order", "write_records", map[string]any{"note": []any{"a", "b"}}, false},
		"numbers on a json field":  {"sale.order", "write_records", map[string]any{"tags_text": []any{1.0, 2.0}}, false},
		"a list on no such field":  {"sale.order", "write_records", map[string]any{"nothing": []any{"a"}}, true},
		"a list, no field types":   {"stock.move", "write_records", map[string]any{"name": []any{"a"}}, true},
		"a list on an untyped one": {"sale.order", "write_records", map[string]any{"untyped": []any{1.0}}, true},
		"false on an untyped one":  {"sale.order", "write_records", map[string]any{"untyped": false}, true},
		"commands still go":        {"sale.order", "write_records", map[string]any{"tag_ids": []any{[]any{4.0, 3.0}}}, false},
		"an empty list still goes": {"sale.order", "write_records", map[string]any{"tag_ids": []any{}}, false},
	} {
		why := agyRecordRefusal(agyCtx(), tc.tool, map[string]any{"model": tc.model, "ids": []any{1.0}, "values": tc.values}, linesFieldLookup)
		if (why != "") != tc.refused {
			t.Errorf("%s: refused=%v, want %v (%s)", name, why != "", tc.refused, why)
		}
	}
}

// Lines are records too: a sensitive model is refused when its records would be
// made (command 0), changed (1) or linked (4) through the lines of another
// record, at any depth.
func TestAgyRecordsLinesOfSensitiveModels(t *testing.T) {
	for name, tc := range map[string]struct {
		model, tool string
		values      map[string]any
		refused     bool
	}{
		"make a user":             {"res.partner", "create_records", map[string]any{"user_ids": []any{[]any{0.0, 0.0, map[string]any{"login": "x"}}}}, true},
		"change a user's rights":  {"res.partner", "write_records", map[string]any{"user_ids": []any{[]any{1.0, 2.0, map[string]any{"name": "x"}}}}, true},
		"link a user":             {"res.partner", "write_records", map[string]any{"user_ids": []any{[]any{4.0, 2.0}}}, true},
		"approver in a new line":  {"sale.order", "create_records", map[string]any{"order_line": []any{[]any{0.0, 0.0, map[string]any{"approver_ids": []any{[]any{4.0, 2.0}}}}}}, true},
		"rights three levels in":  {"sale.order", "write_records", map[string]any{"order_line": []any{[]any{1.0, 7.0, map[string]any{"task_ids": []any{[]any{0.0, 0.0, map[string]any{"tag_ids": []any{[]any{0.0, 0.0, map[string]any{"group_ids": []any{[]any{4.0, 1.0}}}}}}}}}}}}, true},
		"tags of a contact":       {"res.partner", "write_records", map[string]any{"category_id": []any{[]any{4.0, 3.0}}}, false},
		"tasks in a new line":     {"sale.order", "create_records", map[string]any{"order_line": []any{[]any{0.0, 0.0, map[string]any{"task_ids": []any{[]any{0.0, 0.0, map[string]any{"name": "t"}}}}}}}, false},
		"project tags, deep":      {"sale.order", "write_records", map[string]any{"order_line": []any{[]any{1.0, 7.0, map[string]any{"task_ids": []any{[]any{1.0, 3.0, map[string]any{"tag_ids": []any{[]any{4.0, 1.0}}}}}}}}}, false},
		"name of a contact":       {"res.partner", "write_records", map[string]any{"name": "x"}, false},
		"lines of unknown fields": {"sale.order", "create_records", map[string]any{"order_line": []any{[]any{0.0, 0.0, map[string]any{"x_ids": []any{[]any{4.0, 1.0}}}}}}, true},
	} {
		why := agyRecordRefusal(agyCtx(), tc.tool, map[string]any{"model": tc.model, "ids": []any{1.0}, "values": tc.values}, linesFieldLookup)
		if (why != "") != tc.refused {
			t.Errorf("%s: refused=%v, want %v (%s)", name, why != "", tc.refused, why)
		}
	}
}

// What a record sends out once it is there, by a scheduled run or its wizard,
// is not made or changed by agy: mail, text messages, letters, chat messages,
// mailings and digests; nor are records whose making mails people outside:
// meetings, event registrations and requests to sign.
func TestAgyRecordsRefuseWhatIsSentOut(t *testing.T) {
	for _, model := range []string{"mail.mail", "mail.compose.message", "mail.scheduled.message", "mail.message.schedule",
		"sms.sms", "sms.composer", "snailmail.letter", "whatsapp.message", "whatsapp.composer", "mailing.mailing", "digest.digest",
		"calendar.event", "calendar.attendee", "event.registration", "sign.request"} {
		for _, tool := range []string{"create_records", "write_records"} {
			if agyRecordRefusal(agyCtx(), tool, map[string]any{"model": model, "ids": []any{1.0}, "values": map[string]any{"subject": "x"}}, linesFieldLookup) == "" {
				t.Errorf("%s on %s was accepted", tool, model)
			}
		}
	}
	for _, model := range []string{"mailing.contact", "mail.mailx", "event.event", "sign.template"} {
		if why := agyRecordRefusal(agyCtx(), "create_records", map[string]any{"model": model, "values": map[string]any{"subject": "x"}}, linesFieldLookup); why != "" {
			t.Errorf("%s: %s", model, why)
		}
	}
}

// The report tools of the field recorder work as superuser on any report or
// item the arguments name: like its other writing tools, they are not used
// unless the configuration allows them.
func TestAgyReportToolsNotByDefault(t *testing.T) {
	var none config.AgyMCPToolRules
	for _, name := range []string{"add_report_item", "toggle_report_resolved"} {
		if agyMayUseExternal(none, name) {
			t.Errorf("%s is used by default", name)
		}
		if !agyMayUseExternal(config.AgyMCPToolRules{Allow: []string{name}}, name) {
			t.Errorf("%s is refused when allowed", name)
		}
	}
	for _, name := range []string{"create_daily_log", "autofill_daily_log", "submit_daily_log", "link_daily_log_to_weekly",
		"create_my_todo", "create_timesheet", "mark_task_done"} {
		if !agyMayUseExternal(none, name) {
			t.Errorf("%s is no longer used by default", name)
		}
	}
}
