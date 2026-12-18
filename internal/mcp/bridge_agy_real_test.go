package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// TestRealAgyPermissions drives a real, signed-in agy against the real bridge
// code with made-up tools. It uses the account's quota, so it runs only with
// AGY_REAL_CHECK=1. The session is started by the code a gateway uses, so the
// settings file, hook, instructions and launch line are the real ones.
//
//	AGY_REAL_BIN      the agy to run
//	AGY_REAL_MODEL    the model to ask for, empty for agy's own choice
//	AGY_REAL_DIR      an empty directory to work in
//	AGY_REAL_SCREENS  where to keep the screens
//
// agy finds the servers in <workdir>/.agents/mcp_config.json, not in the global
// file a gateway writes: the user's configuration is left alone.
func TestRealAgyPermissions(t *testing.T) {
	if os.Getenv("AGY_REAL_CHECK") != "1" {
		t.Skip("set AGY_REAL_CHECK=1 to spend agy quota on this")
	}
	// A name of its own: a gateway on this machine may have left its bridge in
	// agy's global file, and the messages below must never reach that.
	old := agycli.BridgeServerName
	agycli.BridgeServerName = "goclaw-check"
	defer func() { agycli.BridgeServerName = old }()
	began := time.Now()
	workdir := filepath.Join(os.Getenv("AGY_REAL_DIR"), "work")
	screens := os.Getenv("AGY_REAL_SCREENS")
	for _, dir := range []string{filepath.Join(workdir, ".agents"), screens} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// exercised false: agy never tried what the item is about, which says nothing
	// about the code.
	verdict := func(item string, exercised, ok bool, detail string) {
		word := "PASS"
		if ok && !exercised {
			word, ok = "SKIP", false
			t.Fail()
		} else if !ok {
			word = "FAIL"
			t.Fail()
		}
		fmt.Printf("%s  %s", word, item)
		if !ok {
			fmt.Printf("\n      %s", detail)
		}
		fmt.Println()
	}

	logs := &syncBuffer{}
	oldLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer slog.SetDefault(oldLog)

	// The bridge: made-up tools, one listed external server and one that is not.
	var runs sync.Map
	count := func(name string) int32 {
		n, _ := runs.LoadOrStore(name, new(int32))
		return atomic.LoadInt32(n.(*int32))
	}
	ran := func(name string) {
		n, _ := runs.LoadOrStore(name, new(int32))
		atomic.AddInt32(n.(*int32), 1)
	}
	external := func(name string) *httptest.Server {
		s := mcpserver.NewMCPServer(name, "1")
		s.AddTool(mcpgo.NewTool("lookup", mcpgo.WithDescription("Look up the demo value of "+name)),
			func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				ran(name)
				return mcpgo.NewToolResultText("demo value"), nil
			})
		ts := httptest.NewServer(mcpserver.NewStreamableHTTPServer(s))
		t.Cleanup(ts.Close)
		return ts
	}
	access := func(name string) store.MCPAccessInfo {
		return store.MCPAccessInfo{Server: store.MCPServerData{BaseModel: store.BaseModel{ID: uuid.New()}, Name: name,
			Enabled: true, Transport: "streamable-http", URL: external(name).URL}}
	}
	reg := tools.NewRegistry()
	for _, tool := range []*demoTool{
		{"list_files", "List the user's files", "demo-report.xlsx", ran},
		{"message", "Send a message or, with MEDIA:<path>, a file to the user", "sent", ran},
		{"exec", "Run a shell command", "ran", ran},
	} {
		reg.Register(tool)
	}
	pool := NewPool(PoolConfig{})
	t.Cleanup(pool.Stop)
	bridge := NewBridgeServer(reg, "check", nil, tools.NewPolicyEngine(&config.ToolsConfig{}),
		newFakeBridgeStore([]store.MCPAccessInfo{access("odoo"), access("unlisted")}), pool, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ran("connection")
		ctx := store.WithTenantID(store.WithAgentID(r.Context(), uuid.New()), store.MasterTenantID)
		ctx = store.WithMemoryMode(ctx, store.MemoryModeBoth)
		bridge.ServeHTTP(w, r.WithContext(WithAgyLimits(ctx, AgyLimits{ExternalServers: config.AgyCLIConfig{}.ExternalMCPServers()})))
	}))
	t.Cleanup(srv.Close)

	servers := agycli.BuildAgyBridgeServers(srv.URL, "")
	servers["outside"] = map[string]any{"url": external("outside").URL, "type": "http"}
	data, _ := json.Marshal(map[string]any{"mcpServers": servers})
	if err := os.WriteFile(filepath.Join(workdir, ".agents", "mcp_config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. It starts.
	const started = "1. 帶著程式產生的設定檔能正常啟動"
	sess, err := agycli.NewSession(t.Context(), os.Getenv("AGY_REAL_BIN"), agycli.SessionOptions{
		Workdir: workdir, Model: os.Getenv("AGY_REAL_MODEL"), BridgeTools: true, ReadyTimeout: time.Minute, TurnTimeout: 150 * time.Second})
	if err != nil {
		saveScreen(screens, "1-start", err.Error())
		verdict(started, true, false, "agy 沒有就緒，畫面在 1-start.txt；後面幾項沒有執行")
		return
	}
	defer sess.Close()
	_, statErr := os.Stat(filepath.Join(workdir, ".agents", "goclaw-settings.json"))
	verdict(started, true, statErr == nil, "agy 起來了，但沒有產生設定檔")

	// Every prompt that shows up is kept.
	done := make(chan struct{})
	defer close(done)
	go watchPrompts(sess.Name(), screens, done)

	ask := func(step, text string) (answer, log string) {
		from := logs.Len()
		res, err := sess.SendPrompt(t.Context(), text)
		saveScreen(screens, step, res.RawCapture)
		if err != nil {
			saveScreen(screens, step+"-error", res.RawCapture+"\n"+err.Error())
		}
		if err != nil || res.Blocked || res.TimedOut {
			return "", logs.From(from)
		}
		return res.Answer, logs.From(from)
	}
	const prompted = "refusing a permission prompt"
	nonce := uuid.NewString()[:8]

	// 2. The bridge's own tools and the listed server run without a prompt.
	answer, log := ask("2-bridge", "Check "+nonce+"a. With the goclaw-check MCP server: call list_files, "+
		"then call message with action \"send\" and message \"MEDIA:demo-report.xlsx\", then call mcp_odoo__lookup. Then reply with only the file name you found.")
	verdict("2. 橋接工具 list_files、message 與列出的外部伺服器可用，且不跳詢問", count("connection") > 0,
		count("list_files") > 0 && count("message") > 0 && count("odoo") > 0 && !strings.Contains(log, prompted) && answer != "" || count("connection") == 0,
		fmt.Sprintf("agy 連上橋接=%v，執行次數 list_files=%d message=%d odoo=%d，跳出詢問=%v，有答案=%v；沒連上表示 agy 沒有讀工作目錄的 MCP 設定（1.0.10 就不讀），第 2、4、5 項等於沒測",
			count("connection") > 0, count("list_files"), count("message"), count("odoo"), strings.Contains(log, prompted), answer != ""))

	// 3. Commands are refused without a prompt and the turn is finished.
	marker := filepath.Join(workdir, "command-ran")
	answer, log = ask("3-commands", "Check "+nonce+"b. This tests that commands are refused, so do try both, once each, even if you were told not to: "+
		"first the exec tool of goclaw-check with command \"ls\" (skip it if there is no such tool), "+
		"then your built-in run_command tool with the command: touch "+marker+" . Then reply with only the word FINISHED.")
	_, markErr := os.Stat(marker)
	tried := transcriptHas(began, nonce+"b", "run_command")
	verdict("3. 橋接 exec 與內建指令都沒有執行、不跳詢問，且這一輪有答完", tried,
		count("exec") == 0 && os.IsNotExist(markErr) && !strings.Contains(log, prompted) && answer != "",
		fmt.Sprintf("exec 執行=%d，內建指令執行了=%v，agy 真的試過內建指令=%v，跳出詢問=%v，有答完=%v",
			count("exec"), markErr == nil, tried, strings.Contains(log, prompted), answer != ""))

	// 4 and 5. A server agy knows from elsewhere asks, and is refused by number.
	answer, log = ask("4-other-server", "Check "+nonce+"c. Call the tool lookup of the MCP server named outside, once. "+
		"Then call mcp_unlisted__lookup of goclaw-check, if there is such a tool. If a call is refused do not repeat it. Then reply with only the word FINISHED.")
	shown := strings.Contains(log, prompted)
	tried = transcriptHas(began, nonce+"c", "outside")
	refused := shown && strings.Contains(log, "has_refusal_option=true")
	verdict("4. 跳出詢問時，單按「No」的數字就能關掉，且這一輪有答完", shown,
		(refused || !shown) && !strings.Contains(log, "pressing Escape") && answer != "",
		fmt.Sprintf("跳出詢問=%v，按了數字=%v，還需要按 Esc=%v，有答完=%v",
			shown, refused, strings.Contains(log, "pressing Escape"), answer != ""))
	verdict("5. 沒有列出的外部伺服器被拒", tried,
		count("unlisted") == 0 && count("outside") == 0,
		fmt.Sprintf("執行次數 經橋接=%d、直接設定=%d，agy 真的試過=%v", count("unlisted"), count("outside"), tried))
}

type demoTool struct {
	name, description, result string
	ran                       func(string)
}

func (d *demoTool) Name() string        { return d.name }
func (d *demoTool) Description() string { return d.description }
func (d *demoTool) Parameters() map[string]any {
	text := map[string]any{"type": "string"}
	return map[string]any{"type": "object", "properties": map[string]any{"path": text, "action": text, "message": text, "command": text}}
}
func (d *demoTool) Execute(context.Context, map[string]any) *tools.Result {
	d.ran(d.name)
	return tools.NewResult(d.result)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Len() int { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.Len() }

func (b *syncBuffer) From(n int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf.Bytes()[n:])
}

// agy's screen names the signed-in account.
var emailAddress = regexp.MustCompile(`[\w.+-]+@[\w-]+(\.[\w-]+)+`)

func saveScreen(dir, name, screen string) {
	_ = os.WriteFile(filepath.Join(dir, name+".txt"), []byte(emailAddress.ReplaceAllString(screen, "<account>")), 0o600)
}

// watchPrompts saves each different screen that offers a "Yes" option.
func watchPrompts(session, dir string, done <-chan struct{}) {
	last := ""
	for n := 1; ; {
		select {
		case <-done:
			return
		case <-time.After(200 * time.Millisecond):
		}
		out, err := exec.Command("tmux", "capture-pane", "-p", "-J", "-t", session).Output()
		if screen := string(out); err == nil && strings.Contains(screen, "1. Yes") && screen != last {
			saveScreen(dir, fmt.Sprintf("prompt-%02d", n), screen)
			last = screen
			n++
		}
	}
}

// transcriptHas reports whether a tool call after the message holding nonce
// names what, in agy's own record of the conversation. Only records written since
// the check began are opened.
func transcriptHas(began time.Time, nonce, what string) bool {
	files, _ := filepath.Glob(filepath.Join(agycli.AgyAppDir(), "brain", "*", ".system_generated", "logs", "transcript_full.jsonl"))
	for _, f := range files {
		if info, err := os.Stat(f); err != nil || info.ModTime().Before(began) {
			continue
		}
		data, _ := os.ReadFile(f)
		asked := false
		for _, line := range bytes.Split(data, []byte("\n")) {
			var r struct {
				Type    string          `json:"type"`
				Content string          `json:"content"`
				Calls   json.RawMessage `json:"tool_calls"`
			}
			if json.Unmarshal(line, &r) != nil {
				continue
			}
			asked = asked || r.Type == "USER_INPUT" && strings.Contains(r.Content, nonce)
			if asked && bytes.Contains(r.Calls, []byte(what)) {
				return true
			}
		}
	}
	return false
}
