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
	// ExtraReadTools, ExtraWriteTools and ExtraPartnerTools are tools of the
	// listed servers' own modules: reading tools, writing tools, and writing
	// tools the server runs for a supplier (on_behalf_of_partner).
	ExtraReadTools, ExtraWriteTools, ExtraPartnerTools []string
	// WritableModels are the models create_records, write_records and
	// upload_attachment may write: the model itself, or a prefix when the entry
	// ends in ".". Unset, agy does not get these tools.
	WritableModels []string
}

// reads reports whether name is a reading tool of agy's.
func (l AgyLimits) reads(name string) bool {
	return slices.Contains(agyReadingTools, name) || slices.Contains(l.ExtraReadTools, name)
}

// writes reports whether name is a writing tool of agy's: the gateway names the
// person for it.
func (l AgyLimits) writes(name string) bool {
	return slices.Contains(agyWritingTools, name) || slices.Contains(l.ExtraWriteTools, name) ||
		slices.Contains(l.ExtraPartnerTools, name)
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
			if agyMayUseExternal(l, l.ExternalTools[bt.ServerName()], bt.OriginalName()) {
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

// agyReadingTools are the general tools of an Odoo MCP server that only read.
// Those of the server's own modules are named by the configuration
// (AgyLimits.ExtraReadTools).
var agyReadingTools = []string{"list_models", "get_model_fields", "search_records", "read_records", "count_records",
	"aggregate_records", "full_text_search", "list_attachments", "read_attachment"}

// agyWritingTools are the general tools that add or change records of an Odoo
// MCP server: agy uses them without asking. The gateway names the person they
// act for (agyWriteIdentity) and refuses what would delete (agyRecordRefusal).
// Those of the server's own modules are named by the configuration
// (AgyLimits.ExtraWriteTools, ExtraPartnerTools), and the gateway names the
// person for them as well; list there only tools that act within the person's
// own rights, not as superuser on whatever the arguments name, and that do not
// delete.
var agyWritingTools = []string{"create_records", "write_records", "upload_attachment"}

// agyNeverTools delete records, run any method, call any address, or read or
// change which Odoo user a chat account is. agy never gets them, whatever the
// configuration lists; orm and http hold such operations among others.
var agyNeverTools = []string{"unlink_records", "execute_method", "call_json_api", "call_http_api",
	"resolve_channel_identity", "update_channel_identity", "orm", "http"}

// agyMayUseExternal reports whether agy may use a tool of a listed server: one
// that is listed here or by the administrator. Nothing is concluded from a name.
func agyMayUseExternal(l AgyLimits, rules config.AgyMCPToolRules, name string) bool {
	if slices.Contains(agyNeverTools, name) || slices.Contains(rules.Deny, name) {
		return false
	}
	if slices.Contains(agyWritingTools, name) && len(l.WritableModels) == 0 {
		return false // they write only the models listed: none
	}
	return slices.Contains(rules.Allow, name) || l.reads(name) || l.writes(name)
}

// AgyAllowedOutsideLists returns, as "server/tool", the tools l allows by
// server that are neither reading nor writing tools: the gateway does not name
// the person for them, so they act as the connection's account.
func AgyAllowedOutsideLists(l AgyLimits) []string {
	var out []string
	for _, server := range slices.Sorted(maps.Keys(l.ExternalTools)) {
		for _, name := range l.ExternalTools[server].Allow {
			if !l.reads(name) && !l.writes(name) && !slices.Contains(agyNeverTools, name) {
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
