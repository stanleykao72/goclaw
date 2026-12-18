package mcp

import (
	"context"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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

var agyHiddenServers sync.Map // servers already logged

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
			}
		} else if _, logged := agyHiddenServers.LoadOrStore(bt.ServerName(), true); !logged {
			slog.Warn("mcp.bridge: external server is not in providers.agy_cli.bridge_mcp_servers, agy cannot use it",
				"server", bt.ServerName())
		}
	}
	return out
}

var (
	toolNameWord = regexp.MustCompile(`[A-Z]+[a-z0-9]*|[a-z0-9]+`)
	readingVerbs = []string{"get", "list", "search", "read", "count", "find", "fetch", "lookup", "query", "aggregate",
		"describe", "show", "view"}
	writingVerbs = []string{"create", "write", "update", "delete", "unlink", "remove", "add", "set", "edit", "insert",
		"upsert", "patch", "put", "post", "replace", "clear", "reset", "archive", "cancel", "approve", "confirm",
		"validate", "execute", "exec", "run", "call", "invoke", "send", "reply", "submit", "upload", "import", "save",
		"sync", "move", "copy", "mark", "toggle", "apply", "start", "stop", "end", "link", "log", "register", "publish",
		"enable", "disable", "and", "or"}
)

// agyMayUseExternal reports whether agy may use a tool of a listed server. What
// the lists do not name goes by its name: it must start with a verb that reads
// and hold none that writes. A name that says neither is refused.
func agyMayUseExternal(rules config.AgyMCPToolRules, name string) bool {
	if slices.Contains(rules.Deny, name) {
		return false
	}
	if slices.Contains(rules.Allow, name) {
		return true
	}
	words := toolNameWord.FindAllString(name, -1)
	for i, w := range words {
		words[i] = strings.ToLower(w)
	}
	return len(words) > 0 && slices.Contains(readingVerbs, words[0]) &&
		!slices.ContainsFunc(words, func(w string) bool { return slices.Contains(writingVerbs, w) })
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

// agyCallContext narrows what a tool does for agy.
func agyCallContext(ctx context.Context) context.Context {
	if _, agy := ctx.Value(agyLimitsKey{}).(AgyLimits); !agy {
		return ctx
	}
	return tools.WithCronConversationOnly(ctx)
}
