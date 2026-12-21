package mcp

import (
	"context"
	"errors"
	"testing"
)

func linksFieldLookup(_ context.Context, model string) (map[string]agyFieldInfo, error) {
	types := map[string]map[string]agyFieldInfo{
		"project.task": {"name": {Type: "char"}, "user_ids": {Type: "many2many", Relation: "res.users"},
			"attachment_ids": {Type: "many2many", Relation: "ir.attachment"}},
		"x.role": {"groups_id": {Type: "many2many", Relation: "res.groups"},
			"privilege_ids": {Type: "many2many", Relation: "res.groups.privilege"}},
		"res.users":     {"name": {Type: "char"}},
		"ir.attachment": {"name": {Type: "char"}},
	}
	if t, ok := types[model]; ok {
		return t, nil
	}
	return nil, errors.New("no access")
}

// Linking an existing record (command 4) is refused only for rights: a person
// can be assigned and a file linked. Making or changing records of a sensitive
// model through lines (commands 0 and 1) is refused.
func TestAgyRecordsLinkPeopleAndFilesNotRights(t *testing.T) {
	for name, tc := range map[string]struct {
		model   string
		values  map[string]any
		refused bool
	}{
		"assign a person":        {"project.task", map[string]any{"user_ids": []any{[]any{4.0, 7.0}}}, false},
		"link a file":            {"project.task", map[string]any{"attachment_ids": []any{[]any{4.0, 3.0}}}, false},
		"link a group":           {"x.role", map[string]any{"groups_id": []any{[]any{4.0, 2.0}}}, true},
		"link a privilege":       {"x.role", map[string]any{"privilege_ids": []any{[]any{4.0, 2.0}}}, true},
		"make a person":          {"project.task", map[string]any{"user_ids": []any{[]any{0.0, 0.0, map[string]any{"name": "x"}}}}, true},
		"change a person":        {"project.task", map[string]any{"user_ids": []any{[]any{1.0, 7.0, map[string]any{"name": "x"}}}}, true},
		"make a file":            {"project.task", map[string]any{"attachment_ids": []any{[]any{0.0, 0.0, map[string]any{"name": "x"}}}}, true},
		"assign, then make one":  {"project.task", map[string]any{"user_ids": []any{[]any{4.0, 7.0}, []any{0.0, 0.0, map[string]any{"name": "x"}}}}, true},
		"assign, a list of ids":  {"project.task", map[string]any{"user_ids": []any{7.0}}, true},
		"assign, replacing them": {"project.task", map[string]any{"user_ids": []any{[]any{6.0, 0.0, []any{7.0}}}}, true},
	} {
		why := agyRecordRefusal(agyCtx(), "write_records", map[string]any{"model": tc.model, "ids": []any{1.0}, "values": tc.values}, linksFieldLookup)
		if (why != "") != tc.refused {
			t.Errorf("%s: refused=%v, want %v (%s)", name, why != "", tc.refused, why)
		}
	}
}

// Messages are not made or changed by agy: a message on a channel can be passed
// on to the chat the channel is linked to.
func TestAgyRecordsRefuseMessages(t *testing.T) {
	for _, tool := range []string{"create_records", "write_records"} {
		if agyRecordRefusal(agyCtx(), tool, map[string]any{"model": "mail.message", "ids": []any{1.0},
			"values": map[string]any{"body": "x", "model": "discuss.channel", "res_id": 1.0}}, linksFieldLookup) == "" {
			t.Errorf("%s on mail.message was accepted", tool)
		}
	}
}
