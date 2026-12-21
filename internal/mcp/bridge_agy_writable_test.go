package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/config"
)

func writableFieldLookup(_ context.Context, model string) (map[string]agyFieldInfo, error) {
	types := map[string]map[string]agyFieldInfo{
		"project.task": {"name": {Type: "char"}, "user_ids": {Type: "many2many", Relation: "res.users"},
			"tag_ids": {Type: "many2many", Relation: "project.tags"}, "timesheet_ids": {Type: "one2many", Relation: "account.analytic.line"},
			"child_ids": {Type: "one2many", Relation: "project.task"}, "groups_ids": {Type: "many2many", Relation: "res.groups"}},
		"res.partner": {"name": {Type: "char"}, "user_ids": {Type: "one2many", Relation: "res.users"},
			"child_ids": {Type: "one2many", Relation: "res.partner"}},
		"account.analytic.line": {"name": {Type: "char"}, "label_ids": {Type: "many2many", Relation: "project.tags"}},
		"project.tags":          {"name": {Type: "char"}},
	}
	if t, ok := types[model]; ok {
		return t, nil
	}
	return nil, errors.New("no access")
}

func writableCtx(writable ...string) context.Context {
	return WithAgyLimits(context.Background(), AgyLimits{WritableModels: writable, SensitiveModels: []string{"x_bot."}})
}

// Without writable_models agy gets none of the general record tools, whatever
// the configuration allows; with it, it gets them.
func TestAgyRecordToolsOnlyWithWritableModels(t *testing.T) {
	allowAll := config.AgyMCPToolRules{Allow: []string{"create_records", "write_records", "upload_attachment"}}
	for _, name := range []string{"create_records", "write_records", "upload_attachment"} {
		for _, rules := range []config.AgyMCPToolRules{{}, allowAll} {
			if agyMayUseExternal(AgyLimits{}, rules, name) {
				t.Errorf("%s was given without writable_models (allow=%v)", name, rules.Allow)
			}
		}
		if !agyMayUseExternal(AgyLimits{WritableModels: []string{"project.task"}}, config.AgyMCPToolRules{}, name) {
			t.Errorf("%s was not given with writable_models", name)
		}
		args := map[string]any{"model": "project.task", "id": 1.0, "ids": []any{1.0}, "values": map[string]any{"name": "x"}}
		if agyRecordRefusal(writableCtx(), name, args, writableFieldLookup) == "" {
			t.Errorf("%s was accepted without writable_models", name)
		}
	}
	for _, name := range []string{"search_records", "read_records"} {
		if !agyMayUseExternal(AgyLimits{}, config.AgyMCPToolRules{}, name) {
			t.Errorf("%s was taken away", name)
		}
	}
}

// Only the models listed are written, directly, by a file, or through lines
// that are made, changed or, for a one2many, moved onto the record (command 4
// writes the line). Linking through a many2many writes only the link.
func TestAgyRecordsOnlyWritableModels(t *testing.T) {
	ctx := writableCtx("project.task", "account.analytic.")
	for name, tc := range map[string]struct {
		tool, model string
		values      map[string]any
		refused     bool
	}{
		"a listed model":             {"write_records", "project.task", map[string]any{"name": "x"}, false},
		"a model named after it":     {"write_records", "project.task.type", map[string]any{"name": "x"}, true},
		"a listed prefix":            {"create_records", "account.analytic.line", map[string]any{"name": "x"}, false},
		"not listed":                 {"write_records", "res.partner", map[string]any{"name": "x"}, true},
		"not listed, looks like one": {"write_records", "project.tasks", map[string]any{"name": "x"}, true},
		"a file on a listed one":     {"upload_attachment", "project.task", nil, false},
		"a file on another":          {"upload_attachment", "res.partner", nil, true},
		"new line, listed":           {"write_records", "project.task", map[string]any{"timesheet_ids": []any{[]any{0.0, 0.0, map[string]any{"name": "x"}}}}, false},
		"new line, not listed":       {"write_records", "project.task", map[string]any{"tag_ids": []any{[]any{0.0, 0.0, map[string]any{"name": "x"}}}}, true},
		"changed line, not listed":   {"write_records", "project.task", map[string]any{"tag_ids": []any{[]any{1.0, 3.0, map[string]any{"name": "x"}}}}, true},
		"deep line, not listed":      {"create_records", "project.task", map[string]any{"timesheet_ids": []any{[]any{0.0, 0.0, map[string]any{"label_ids": []any{[]any{0.0, 0.0, map[string]any{"name": "x"}}}}}}}, true},
		"one2many moved, listed":     {"write_records", "project.task", map[string]any{"timesheet_ids": []any{[]any{4.0, 9.0}}}, false},
		"one2many moved, same model": {"write_records", "project.task", map[string]any{"child_ids": []any{[]any{4.0, 9.0}}}, false},
		"many2many link, not listed": {"write_records", "project.task", map[string]any{"tag_ids": []any{[]any{4.0, 3.0}}}, false},
		"assign a person":            {"write_records", "project.task", map[string]any{"user_ids": []any{[]any{4.0, 7.0}}}, false},
		"link rights":                {"write_records", "project.task", map[string]any{"groups_ids": []any{[]any{4.0, 2.0}}}, true},
	} {
		args := map[string]any{"model": tc.model, "id": 1.0, "ids": []any{1.0}, "values": tc.values}
		why := agyRecordRefusal(ctx, tc.tool, args, writableFieldLookup)
		if (why != "") != tc.refused {
			t.Errorf("%s: refused=%v, want %v (%s)", name, why != "", tc.refused, why)
		}
	}
	// A one2many's command 4 writes the line: its model must be listed.
	partner := writableCtx("res.partner")
	if agyRecordRefusal(partner, "write_records", map[string]any{"model": "res.partner", "ids": []any{1.0},
		"values": map[string]any{"user_ids": []any{[]any{4.0, 7.0}}}}, writableFieldLookup) == "" {
		t.Error("a user was moved onto a contact")
	}
	if why := agyRecordRefusal(partner, "write_records", map[string]any{"model": "res.partner", "ids": []any{1.0},
		"values": map[string]any{"child_ids": []any{[]any{4.0, 7.0}}}}, writableFieldLookup); why != "" {
		t.Errorf("a listed contact moved onto a contact: %s", why)
	}
}

// What is sensitive stays refused when the list names it.
func TestAgyWritableModelsDoNotOpenSensitiveOnes(t *testing.T) {
	ctx := writableCtx("res.", "mail.", "ir.", "x_bot.", "project.task")
	for _, model := range []string{"res.users", "res.groups", "mail.mail", "mail.message", "mail.followers", "mail.template",
		"ir.cron", "x_bot.config"} {
		for _, tool := range []string{"create_records", "write_records", "upload_attachment"} {
			args := map[string]any{"model": model, "id": 1.0, "ids": []any{1.0}, "values": map[string]any{"name": "x"}}
			if agyRecordRefusal(ctx, tool, args, writableFieldLookup) == "" {
				t.Errorf("%s on %s was accepted", tool, model)
			}
		}
	}
	if why := agyRecordRefusal(ctx, "write_records", map[string]any{"model": "res.partner", "ids": []any{1.0},
		"values": map[string]any{"name": "x"}}, writableFieldLookup); why != "" {
		t.Errorf("res.partner: %s", why)
	}
	if agyRecordRefusal(ctx, "write_records", map[string]any{"model": "res.partner", "ids": []any{1.0},
		"values": map[string]any{"user_ids": []any{[]any{4.0, 7.0}}}}, writableFieldLookup) == "" {
		t.Error("a user was moved onto a contact although users are sensitive")
	}
}

// A writable model is that model only; an entry ending in "." is a prefix. The
// task's stages and recurrences are not tasks.
func TestAgyWritableModelsMatchExactly(t *testing.T) {
	ctx := writableCtx("project.task", "account.analytic.")
	for model, refused := range map[string]bool{"project.task": false, "project.task.type": true, "project.task.recurrence": true,
		"project.tasks": true, "account.analytic.line": false, "account.analytic": true} {
		why := agyRecordRefusal(ctx, "write_records", map[string]any{"model": model, "ids": []any{1.0}, "values": map[string]any{"name": "x"}}, writableFieldLookup)
		if (why != "") != refused {
			t.Errorf("%s: refused=%v, want %v (%s)", model, why != "", refused, why)
		}
	}
}
