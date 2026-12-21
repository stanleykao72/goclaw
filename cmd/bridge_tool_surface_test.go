package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// preUpgradeBridgeTools is the fixed builtin surface the bridge exposed before
// the upstream merge (controller ruling: an upgrade must not widen it). It is
// the upper bound for what a claude-cli agent can list or call, whatever the
// agent policy allows.
var preUpgradeBridgeTools = []string{
	"browser", "create_image", "cron", "edit", "exec", "list_files",
	"memory_get", "memory_search", "message", "notebook_recall", "read_file",
	"read_image", "remember_agent", "remember_shared", "session_status",
	"sessions_history", "sessions_list", "sessions_send", "skill_search",
	"team_tasks", "tts", "use_skill", "web_fetch", "web_search", "write_file",
}

// bridgeToolsList runs tools/list against the real bridge built on the real
// registry from setupToolRegistry, as a caller carrying the given agent policy.
func bridgeToolsList(t *testing.T, policy *config.ToolPolicySpec) []string {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Tools.Browser.Enabled = false
	reg, _, _, _, _, _, _, _, _, toolPE, _, _, err := setupToolRegistry(cfg, cfg.Agents.Defaults.Workspace, providers.NewRegistry(nil))
	if err != nil {
		t.Fatalf("setupToolRegistry: %v", err)
	}
	// setupToolRegistry registers the base tools; the rest are wired later in the
	// gateway start-up from stores that need a database (use_skill, delegate,
	// workstation_exec, psql, git, ...). Register inert stand-ins under those
	// names so the list below covers the whole surface a running gateway has.
	for _, name := range lateWiredToolNames {
		if _, ok := reg.Get(name); !ok {
			reg.Register(stubTool(name))
		}
	}
	return bridgeListFrom(t, mcpbridge.NewBridgeServer(reg, "test", nil, toolPE, nil, nil, nil), policy)
}

// bridgeListFrom runs tools/list against bridge as a caller with policy.
func bridgeListFrom(t *testing.T, bridge http.Handler, policy *config.ToolPolicySpec) []string {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithMemoryMode(r.Context(), store.MemoryModeBoth)
		if policy != nil {
			ctx = tools.WithToolAgentPolicy(ctx, policy)
		}
		bridge.ServeHTTP(w, r.WithContext(ctx))
	})

	post := func(method string, params any, sid string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest(http.MethodPost, "/mcp/bridge", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	initRec := post("initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "test", "version": "1"},
	}, "")
	if initRec.Code != http.StatusOK {
		t.Fatalf("initialize answered %d: %s", initRec.Code, initRec.Body.String())
	}
	rec := post("tools/list", map[string]any{}, initRec.Header().Get("Mcp-Session-Id"))
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list answered %d: %s", rec.Code, rec.Body.String())
	}
	text := rec.Body.String()
	if i := strings.Index(text, "data:"); i >= 0 {
		text = strings.TrimSpace(strings.SplitN(text[i+len("data:"):], "\n", 2)[0])
	}
	var out struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("tools/list answer is not JSON: %q", rec.Body.String())
	}
	var names []string
	for _, tl := range out.Result.Tools {
		names = append(names, tl.Name)
	}
	sort.Strings(names)
	return names
}

func TestBridgeToolSurface_NeverWiderThanPreUpgrade(t *testing.T) {
	allowed := map[string]bool{}
	for _, n := range preUpgradeBridgeTools {
		allowed[n] = true
	}
	cases := map[string]*config.ToolPolicySpec{
		"no policy (legacy caller)":      nil,
		"default tools_config {} (full)": {},
		"policy also-allows exec tools":  {AlsoAllow: []string{"workstation_exec", "psql", "git", "delegate", "spawn"}},
	}
	for name, policy := range cases {
		t.Run(name, func(t *testing.T) {
			names := bridgeToolsList(t, policy)
			t.Logf("tools/list (%d): %s", len(names), strings.Join(names, " "))
			var extra []string
			for _, n := range names {
				if !allowed[n] {
					extra = append(extra, n)
				}
			}
			if len(extra) > 0 {
				t.Fatalf("bridge lists builtin tools outside the pre-upgrade set: %v", extra)
			}
			if name == "default tools_config {} (full)" && !contains(names, "use_skill") {
				t.Fatalf("use_skill must stay available to policy agents: %v", names)
			}
		})
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// lateWiredToolNames are builtin tools a running gateway registers after
// setupToolRegistry (see wireExtraTools / wireWorkstationTools and the skill and
// team set-up), plus the two the bridge hard-excludes.
var lateWiredToolNames = []string{
	"use_skill", "skill_search", "skill_manage", "publish_skill", "delegate", "spawn",
	"create_forum_topic", "workstation_exec", "psql", "git", "send_file", "vault_read",
	"vault_search", "wait", "datetime", "heartbeat", "claude_remote", "create_video",
	"read_audio", "read_document", "read_video", "list_group_members", "zalo_list_groups",
	"telegram_manager", "browser", "cron", "message", "sessions_list", "session_status",
	"sessions_history", "sessions_send", "team_tasks", "web_search",
}

type stubTool string

func (s stubTool) Name() string        { return string(s) }
func (s stubTool) Description() string { return "stub " + string(s) }
func (s stubTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (s stubTool) Execute(context.Context, map[string]any) *tools.Result {
	return tools.NewResult("ok")
}
