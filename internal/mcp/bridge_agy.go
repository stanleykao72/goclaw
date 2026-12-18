package mcp

import (
	"context"
	"log/slog"
	"slices"
	"sync"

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
// to, normally the default one).
var agyBridgeTools = map[string]bool{
	"read_file": true, "write_file": true, "list_files": true, "edit": true,
	"create_spreadsheet": true, "message": true,
	"web_search": true, "web_fetch": true, "browser": true,
	"memory_search": true, "memory_get": true, "notebook_recall": true,
	"remember_shared": true, "remember_agent": true, "skill_search": true, "use_skill": true,
	"read_image": true, "create_image": true, "tts": true,
	"sessions_list": true, "session_status": true, "sessions_history": true,
	"cron": true, // see agyCronRefusal
}

// agyAllowsTool reports whether the caller may use a tool of GoClaw's own; true
// for every caller that is not agy.
func agyAllowsTool(ctx context.Context, name string) bool {
	l, agy := ctx.Value(agyLimitsKey{}).(AgyLimits)
	return !agy || agyBridgeTools[name] && !(name == "cron" && l.CronCommands)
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
			out = append(out, t)
		} else if _, logged := agyHiddenServers.LoadOrStore(bt.ServerName(), true); !logged {
			slog.Warn("mcp.bridge: external server is not in providers.agy_cli.bridge_mcp_servers, agy cannot use it",
				"server", bt.ServerName())
		}
	}
	return out
}

// agyCronFields are the fields of a cron job agy may set. Others are refused:
// a job can name another agent or model provider, which may run commands, or be
// a command itself.
var agyCronFields = []string{"name", "schedule", "message", "deliver", "channel", "to",
	"deliverChannel", "deliverTo", "deleteAfterRun", "enabled", "stateless"}

// agyCronRefusal returns why a cron call from agy is refused, "" when it is not.
func agyCronRefusal(ctx context.Context, name string, args map[string]any) string {
	if _, agy := ctx.Value(agyLimitsKey{}).(AgyLimits); !agy || name != "cron" {
		return ""
	}
	for _, part := range []string{"job", "patch"} {
		fields, _ := args[part].(map[string]any)
		for f := range fields {
			if !slices.Contains(agyCronFields, f) {
				return "cron: " + part + "." + f + " cannot be set here; leave it out"
			}
		}
	}
	return ""
}
