package mcp

import (
	"context"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/bootstrap"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// bridge_agy.go narrows the bridge for agy sessions. agy calls every tool of
// the bridge without asking anyone, so what must not run unasked is refused
// here, where the server a tool comes from is known. The claude-cli path, which
// carries no AgyLimits, is not affected.

// AgyLimits marks a request as coming from an agy session.
type AgyLimits struct {
	// ExternalServers names the external MCP servers, as registered in GoClaw,
	// whose tools agy may use. Every other server is refused.
	ExternalServers []string
	// ExternalTools says, by server name, which of their tools agy may use; see
	// agyMayUseExternal for the tools it does not name.
	ExternalTools map[string]config.AgyMCPToolRules
	// Subagent: the tools denied to subagents are denied here too.
	Subagent bool
	// CronCommands says that cron jobs may be shell commands on this gateway:
	// cron is refused then.
	CronCommands bool
	// SensitiveModels are models, besides agySensitiveModels, that agy may not
	// add to or change; same form.
	SensitiveModels []string
}

type agyLimitsKey struct{}

// WithAgyLimits applies l to the bridge requests made with the context.
func WithAgyLimits(ctx context.Context, l AgyLimits) context.Context {
	return context.WithValue(ctx, agyLimitsKey{}, l)
}

// agyBridgeTools are GoClaw's own tools agy may use. A tool that is not listed
// is refused. Left out because they can run commands on the host, directly or
// through an agent that can, with nobody approving (exec approval is off by
// default): exec, workstation_exec, delegate and team_tasks (work for another
// agent), sessions_send (answered by the agent the "system" channel is routed
// to, normally the default one). browser is left out because it works from inside
// the host's network.
var agyBridgeTools = map[string]bool{
	"read_file": true, "write_file": true, "list_files": true, "edit": true,
	"create_spreadsheet": true, "message": true,
	"web_search": true, "web_fetch": true,
	"memory_search": true, "memory_get": true, "notebook_recall": true,
	"remember_shared": true, "remember_agent": true, "skill_search": true, "use_skill": true,
	"read_image": true, "create_image": true, "tts": true,
	"sessions_list": true, "session_status": true, "sessions_history": true,
	"cron": true, // see agyCallRefusal
}

// agyAllowsTool reports whether the caller may use a tool of GoClaw's own; true
// for every caller that is not agy. Without an agent agy may use nothing: there
// is nobody whose rights could be checked.
func agyAllowsTool(ctx context.Context, name string) bool {
	l, agy := ctx.Value(agyLimitsKey{}).(AgyLimits)
	if !agy {
		return true
	}
	if l.Subagent && (slices.Contains(tools.SubagentDenyAlways, name) || slices.Contains(tools.SubagentDenyLeaf, name)) {
		return false
	}
	return store.AgentIDFromContext(ctx) != uuid.Nil && agyBridgeTools[name] && !(name == "cron" && l.CronCommands)
}

var agyHidden sync.Map // servers and tools already logged

// agyExternalTools drops the tools of servers agy may not use. It goes by the
// server's registered name, not by the tool name: the prefix of that is free
// text, and "a-b" and "a_b" get the same one.
func agyExternalTools(ctx context.Context, all []tools.Tool) []tools.Tool {
	l, agy := ctx.Value(agyLimitsKey{}).(AgyLimits)
	if !agy {
		return all
	}
	var out []tools.Tool
	for _, t := range all {
		bt, ok := t.(*BridgeTool)
		if !ok {
			continue
		}
		if slices.Contains(l.ExternalServers, bt.ServerName()) {
			if agyMayUseExternal(l.ExternalTools[bt.ServerName()], bt.OriginalName()) {
				out = append(out, t)
			} else if _, logged := agyHidden.LoadOrStore([2]string{bt.ServerName(), bt.OriginalName()}, true); !logged {
				slog.Info("mcp.bridge: external tool is not allowed for agy, see providers.agy_cli.bridge_mcp_tools",
					"server", bt.ServerName(), "tool", bt.OriginalName())
			}
		} else if _, logged := agyHidden.LoadOrStore(bt.ServerName(), true); !logged {
			slog.Warn("mcp.bridge: external server is not in providers.agy_cli.bridge_mcp_servers, agy cannot use it",
				"server", bt.ServerName())
		}
	}
	return out
}

// agyReadingTools are the tools of an Odoo MCP server that only read: the
// general ones and those of the daily log, to-dos and field records.
var agyReadingTools = []string{"list_models", "get_model_fields", "search_records", "read_records", "count_records",
	"aggregate_records", "full_text_search", "list_attachments", "read_attachment",
	"read_daily_log", "list_my_daily_logs", "list_my_todos", "get_field_progress", "list_field_positions",
	"get_field_session_context", "list_projects", "get_weekly_report", "list_vendor_tasks"}

// agyWritingTools add or change records of an Odoo MCP server: agy uses them
// without asking. The gateway names the person they act for
// (agyWriteIdentity), and create_records and write_records may not delete
// (agyRecordRefusal). The methods the others call were followed: none deletes.
// dashboard, gantt, cad_date and spreadsheet also read. Not here:
//   - create_helpdesk_ticket names its sender by channel_uid, which nothing
//     checks against the person.
//   - the field recorder's writing tools (start_field_session, move_field_next,
//     end_field_session, save_field_measurement, save_field_quantity,
//     correct_field_last, apply_field_same, mark_field_status,
//     upload_field_photo) and its report tools (add_report_item,
//     toggle_report_resolved) work as superuser on whatever session, employee,
//     working plan, report or item the arguments name, so naming the person
//     does not keep them to the person's own records.
var agyWritingTools = []string{"create_records", "write_records", "upload_attachment",
	"create_daily_log", "autofill_daily_log", "submit_daily_log", "link_daily_log_to_weekly",
	"create_my_todo", "create_timesheet", "mark_task_done",
	"report_task_progress", "upload_task_photo",
	"cad_date", "gantt", "dashboard", "spreadsheet"}

// agyNeverTools delete records, run any method, call any address, or read or
// change which Odoo user a chat account is. agy never gets them, whatever the
// configuration lists; orm and http hold such operations among others.
var agyNeverTools = []string{"unlink_records", "execute_method", "call_json_api", "call_http_api",
	"resolve_channel_identity", "update_channel_identity", "orm", "http"}

// agyMayUseExternal reports whether agy may use a tool of a listed server: one
// that is listed here or by the administrator. Nothing is concluded from a name.
func agyMayUseExternal(rules config.AgyMCPToolRules, name string) bool {
	if slices.Contains(agyNeverTools, name) || slices.Contains(rules.Deny, name) {
		return false
	}
	return slices.Contains(rules.Allow, name) || slices.Contains(agyReadingTools, name) || slices.Contains(agyWritingTools, name)
}

// AgyAllowedOutsideLists returns, as "server/tool", the tools rules allow that
// are neither reading nor writing tools: the gateway does not name the person
// for them, so they act as the connection's account.
func AgyAllowedOutsideLists(rules map[string]config.AgyMCPToolRules) []string {
	var out []string
	for _, server := range slices.Sorted(maps.Keys(rules)) {
		for _, name := range rules[server].Allow {
			if !slices.Contains(agyReadingTools, name) && !slices.Contains(agyWritingTools, name) && !slices.Contains(agyNeverTools, name) {
				out = append(out, server+"/"+name)
			}
		}
	}
	return out
}

// agyCronFields are the fields of a cron job agy may set. Others are refused:
// a job can name another agent or model provider, which may run commands, be a
// command itself, or send its result to another conversation.
var agyCronFields = []string{"name", "schedule", "message", "deliver", "channel", "to",
	"deleteAfterRun", "enabled", "stateless"}

// agyCallRefusal returns why a call from agy is refused for what it asks, ""
// when it is not.
func agyCallRefusal(ctx context.Context, name string, args map[string]any) string {
	if _, agy := ctx.Value(agyLimitsKey{}).(AgyLimits); !agy {
		return ""
	}
	if name == "write_file" || name == "edit" {
		// Agents may change it otherwise, but it is one file for all their users
		// and tells the agent what to do on its own.
		path, _ := args["path"].(string)
		if filepath.Base(path) == bootstrap.HeartbeatFile && store.AgentTypeFromContext(ctx) != store.AgentTypeOpen {
			return bootstrap.HeartbeatFile + " is shared by every user of this agent and cannot be changed here"
		}
	}
	if name != "cron" {
		return ""
	}
	id, _ := args["jobId"].(string)
	alias, _ := args["id"].(string)
	if args["action"] == "runs" && id == "" && alias == "" {
		return "cron: runs needs a jobId here"
	}
	here := map[string]string{"channel": tools.ToolChannelFromCtx(ctx), "to": tools.ToolChatIDFromCtx(ctx)}
	for _, part := range []string{"job", "patch"} {
		fields, _ := args[part].(map[string]any)
		for f, v := range fields {
			if own, recipient := here[f]; recipient && v != any(own) {
				return "cron: the result can only go to this conversation; leave " + part + "." + f + " out"
			}
			if !slices.Contains(agyCronFields, f) {
				return "cron: " + part + "." + f + " cannot be set here; leave it out"
			}
		}
	}
	return ""
}

// agyDelegationRefusal returns why a call to an external server is refused for
// the person it names, "" when it is not. An Odoo server lets an account that may
// act for others do so for whoever is named. The argument is not just taken out:
// the call would then have the rights of the account itself.
func agyDelegationRefusal(ctx context.Context, args map[string]any) string {
	if _, agy := ctx.Value(agyLimitsKey{}).(AgyLimits); !agy {
		return ""
	}
	channel, sender := tools.ToolChannelTypeFromCtx(ctx), store.SenderIDFromContext(ctx)
	for _, name := range []string{"on_behalf_of", "on_behalf_of_partner"} {
		if who, given := args[name]; given && (channel == "" || sender == "" || who != any(channel+":"+sender)) {
			return name + " can only name the person of this conversation. Do not make this call for anyone else; tell the user that it cannot be done"
		}
	}
	return ""
}

// agyCallContext narrows what a tool does for agy.
func agyCallContext(ctx context.Context) context.Context {
	if _, agy := ctx.Value(agyLimitsKey{}).(AgyLimits); !agy {
		return ctx
	}
	return tools.WithCronConversationOnly(ctx)
}
