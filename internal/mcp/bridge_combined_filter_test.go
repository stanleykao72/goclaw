package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// Spec: gateway-bridge-security > Bridge tool exposure respects both policy and
// memory mode (design D7, tasks 3.8a). These tests go through the REAL bridge
// handler (NewBridgeServer → streamable HTTP, JSON-RPC tools/list + tools/call),
// not just the filter functions, so a filter that is registered but not applied
// (e.g. a second WithToolFilter replacing the first) is caught.

type recordingTool struct {
	name string
	mu   *sync.Mutex
	runs map[string]int
}

func (r *recordingTool) Name() string               { return r.name }
func (r *recordingTool) Description() string        { return "recording " + r.name }
func (r *recordingTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (r *recordingTool) Execute(context.Context, map[string]any) *tools.Result {
	r.mu.Lock()
	r.runs[r.name]++
	r.mu.Unlock()
	return &tools.Result{ForLLM: "executed " + r.name}
}

type bridgeHarness struct {
	srv  *httptest.Server
	mu   *sync.Mutex
	runs map[string]int
}

// newBridgeHarness builds a real bridge over a registry holding `names`, and a
// front handler that injects the given caller context (agent policy + memory
// mode), as bridgeContextMiddleware does after HMAC verification.
func newBridgeHarness(t *testing.T, names []string, inject func(context.Context) context.Context) *bridgeHarness {
	t.Helper()
	h := &bridgeHarness{mu: &sync.Mutex{}, runs: map[string]int{}}
	reg := tools.NewRegistry()
	for _, n := range names {
		reg.Register(&recordingTool{name: n, mu: h.mu, runs: h.runs})
	}
	pe := tools.NewPolicyEngine(&config.ToolsConfig{})
	bridge := NewBridgeServer(reg, "test", nil, pe, nil, nil, nil)
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridge.ServeHTTP(w, r.WithContext(inject(r.Context())))
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *bridgeHarness) rpc(t *testing.T, method string, params any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	text := string(raw)
	// The streamable transport may answer as SSE ("data: {...}"); take the JSON payload.
	if i := strings.Index(text, "data:"); i >= 0 {
		text = strings.TrimSpace(strings.SplitN(text[i+len("data:"):], "\n", 2)[0])
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s: non-JSON response (status %d): %q", method, resp.StatusCode, string(raw))
	}
	return out
}

func (h *bridgeHarness) listed(t *testing.T) []string {
	t.Helper()
	out := h.rpc(t, "tools/list", map[string]any{})
	res, _ := out["result"].(map[string]any)
	items, _ := res["tools"].([]any)
	var names []string
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			names = append(names, m["name"].(string))
		}
	}
	slices.Sort(names)
	return names
}

// call returns (isError, text).
func (h *bridgeHarness) call(t *testing.T, tool string) (bool, string) {
	t.Helper()
	out := h.rpc(t, "tools/call", map[string]any{"name": tool, "arguments": map[string]any{}})
	res, _ := out["result"].(map[string]any)
	if res == nil {
		return true, "rpc error: " + toJSON(out["error"])
	}
	isErr, _ := res["isError"].(bool)
	text := ""
	if content, _ := res["content"].([]any); len(content) > 0 {
		if m, ok := content[0].(map[string]any); ok {
			text, _ = m["text"].(string)
		}
	}
	return isErr, text
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func (h *bridgeHarness) executed(name string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runs[name]
}

var memoryToolNames = []string{"memory_search", "memory_get", "memory_expand", "notebook_recall", "remember_shared", "remember_agent"}

func callerCtx(allow []string, memoryMode string) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		if allow != nil {
			ctx = tools.WithToolAgentPolicy(ctx, &config.ToolPolicySpec{Allow: allow})
		}
		if memoryMode != "" {
			ctx = store.WithMemoryMode(ctx, memoryMode)
		}
		return ctx
	}
}

// Both filters active at once: one tool is denied ONLY by agent policy
// (memory_search: memory mode vault allows it, policy omits it), another ONLY by
// memory mode (notebook_recall: policy allows it, mode vault hides the notebook
// family). Neither may be listed and neither may be called.
func TestBridge_BothFiltersActive_NeitherListedNorCallable(t *testing.T) {
	allow := []string{"memory_get", "notebook_recall", "read_file"} // memory_search NOT allowed by policy
	h := newBridgeHarness(t, append([]string{"read_file"}, memoryToolNames...), callerCtx(allow, store.MemoryModeVault))

	got := h.listed(t)
	want := []string{"memory_get", "read_file"}
	if !slices.Equal(got, want) {
		t.Fatalf("listed tools = %v, want %v (memory_search denied by policy only, notebook_recall denied by memory mode only)", got, want)
	}

	for _, denied := range []string{"memory_search", "notebook_recall"} {
		isErr, text := h.call(t, denied)
		if !isErr {
			t.Errorf("%s was callable (result %q) — must be rejected", denied, text)
		}
		if n := h.executed(denied); n != 0 {
			t.Errorf("%s Execute ran %d time(s) — must never run", denied, n)
		}
	}
	// Control: the intersection is still callable.
	for _, ok := range []string{"memory_get", "read_file"} {
		if isErr, text := h.call(t, ok); isErr {
			t.Errorf("%s should be callable, got error %q", ok, text)
		}
	}
}

// Reverse test 1: policy DENIES, memory mode ALLOWS.
func TestBridge_PolicyDeniesMemoryModeAllows_Hidden(t *testing.T) {
	allow := []string{"read_file"} // memory_get not in policy
	h := newBridgeHarness(t, []string{"read_file", "memory_get"}, callerCtx(allow, store.MemoryModeVault))
	if got := h.listed(t); !slices.Equal(got, []string{"read_file"}) {
		t.Fatalf("listed = %v, want [read_file]", got)
	}
	if isErr, _ := h.call(t, "memory_get"); !isErr || h.executed("memory_get") != 0 {
		t.Fatalf("memory_get (policy-denied, mode-allowed) must be rejected and never executed (executed=%d)", h.executed("memory_get"))
	}
}

// Reverse test 2: policy ALLOWS, memory mode DENIES (notebook-only agent must not see vault tools).
func TestBridge_PolicyAllowsMemoryModeDenies_Hidden(t *testing.T) {
	allow := []string{"read_file", "memory_search", "memory_get", "memory_expand", "notebook_recall"}
	h := newBridgeHarness(t, []string{"read_file", "memory_search", "memory_get", "memory_expand", "notebook_recall"}, callerCtx(allow, store.MemoryModeNotebook))
	if got := h.listed(t); !slices.Equal(got, []string{"notebook_recall", "read_file"}) {
		t.Fatalf("listed = %v, want [notebook_recall read_file] (vault family hidden in notebook mode)", got)
	}
	for _, name := range []string{"memory_search", "memory_get", "memory_expand"} {
		if isErr, _ := h.call(t, name); !isErr || h.executed(name) != 0 {
			t.Fatalf("%s (policy-allowed, mode-denied) must be rejected and never executed (executed=%d)", name, h.executed(name))
		}
	}
}

// Per-user / per-agent EXTERNAL MCP tools are seeded onto the request session
// only after the grant + credential resolution (makeSeedExternalTools), and are
// not registry builtins. The combined list filter must not hide them (they have
// no entry in the registry or in BridgeToolNames), while memory-mode and policy
// still apply to builtins in the same list.
func TestBridgeToolFilter_KeepsSeededExternalTools(t *testing.T) {
	reg := bridgeTestRegistry("read_file", "notebook_recall")
	pe := tools.NewPolicyEngine(&config.ToolsConfig{})
	filter := newBridgeToolFilter(reg, pe)
	ctx := tools.WithToolAgentPolicy(context.Background(), &config.ToolPolicySpec{Allow: []string{"read_file", "notebook_recall"}})
	ctx = store.WithMemoryMode(ctx, store.MemoryModeVault)

	in := []mcpgo.Tool{{Name: "read_file"}, {Name: "notebook_recall"}, {Name: "odoo-prod__query"}}
	got := toolNames(filter(ctx, in))
	want := []string{"read_file", "odoo-prod__query"}
	if !slices.Equal(got, want) {
		t.Fatalf("filtered = %v, want %v (external tool kept; notebook_recall hidden by vault mode)", got, want)
	}
}

// Mode "both"/unset keeps the policy-allowed memory tools (no regression).
func TestBridge_ModeBothExposesPolicyAllowedMemoryTools(t *testing.T) {
	allow := []string{"memory_search", "notebook_recall"}
	h := newBridgeHarness(t, memoryToolNames, callerCtx(allow, store.MemoryModeBoth))
	if got := h.listed(t); !slices.Equal(got, []string{"memory_search", "notebook_recall"}) {
		t.Fatalf("listed = %v, want [memory_search notebook_recall]", got)
	}
}
