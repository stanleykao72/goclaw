package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/channels/lineworks"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/gateway"
	"github.com/nextlevelbuilder/goclaw/internal/hostpaths"
	mcpbridge "github.com/nextlevelbuilder/goclaw/internal/mcp"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// These tests follow an Excel file from the tool call to the LINE WORKS API,
// which a local server stands in for.

const (
	deliveryChannel = "room"
	deliveryUser    = "u-1"
	deliverySession = "agent:helper:room:direct:u-1"
	deliveryFile    = "十二月_銷售.xlsx" // asked for with a space, see salesSheet
)

type lineWorksServer struct {
	mu       sync.Mutex
	uploads  map[string][]byte
	messages []map[string]any
	paths    []string
}

func (f *lineWorksServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/token"):
		io.WriteString(w, `{"access_token":"tok","expires_in":"3600"}`)
	case strings.HasSuffix(r.URL.Path, "/attachments"):
		io.WriteString(w, `{"fileId":"f1","uploadUrl":"https://apis-storage.worksmobile.com/upload/f1"}`)
	case strings.HasPrefix(r.URL.Path, "/upload/"):
		file, header, err := r.FormFile("Filedata")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.uploads[header.Filename], _ = io.ReadAll(file)
		w.WriteHeader(http.StatusCreated)
	case strings.HasSuffix(r.URL.Path, "/messages"):
		var body struct{ Content map[string]any }
		json.NewDecoder(r.Body).Decode(&body)
		f.messages = append(f.messages, body.Content)
		f.paths = append(f.paths, r.URL.Path)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// toLocal sends every request to the local server, whatever host it names.
type toLocal struct {
	to   *url.URL
	base http.RoundTripper
}

func (t toLocal) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.URL.Scheme, c.URL.Host, c.Host = t.to.Scheme, t.to.Host, t.to.Host
	return t.base.RoundTrip(c)
}

type deliveryRig struct {
	fake  *lineWorksServer
	bus   *bus.MessageBus
	tools *tools.Registry
	base  string // the assistant's workspace on the host
	flush func() // delivers everything published so far
}

func newDeliveryRig(t *testing.T) *deliveryRig {
	t.Helper()
	fake := &lineWorksServer{uploads: map[string][]byte{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	to, _ := url.Parse(srv.URL)
	real := http.DefaultTransport
	http.DefaultTransport = toLocal{to: to, base: &http.Transport{}}
	t.Cleanup(func() { http.DefaultTransport = real })

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	creds, _ := json.Marshal(map[string]string{
		"bot_id": "1", "bot_secret": "b", "client_id": "c", "client_secret": "s", "service_account": "a",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
	})
	mb := bus.New()
	ch, err := lineworks.Factory(deliveryChannel, creds, nil, mb, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	manager := channels.NewManager(mb)
	manager.RegisterChannel(deliveryChannel, ch)
	if err := manager.StartAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	flush := func() { once.Do(func() { manager.StopAll(context.Background()) }) }
	t.Cleanup(flush)

	base := filepath.Join(t.TempDir(), "host-home")
	hostpaths.AddRoot(base) // as the gateway does for its workspace
	reg := tools.NewRegistry()
	registerSpreadsheetTool(reg, &store.Stores{})
	reg.Enable(spreadsheetTool)
	message := tools.NewMessageTool(base, true)
	message.SetMessageBus(mb)
	reg.Register(message)
	return &deliveryRig{fake: fake, bus: mb, tools: reg, base: base, flush: flush}
}

// wantDelivered checks what the person received: one readable Excel file, and
// text that neither names a host directory nor says the file is missing.
func (r *deliveryRig) wantDelivered(t *testing.T) {
	t.Helper()
	r.flush()
	r.fake.mu.Lock()
	defer r.fake.mu.Unlock()

	data, ok := r.fake.uploads[deliveryFile]
	if !ok || len(r.fake.uploads) != 1 {
		t.Fatalf("%d uploads, the file among them: %v; messages: %v", len(r.fake.uploads), ok, r.fake.messages)
	}
	book, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("what arrived is not an Excel file: %v", err)
	}
	defer book.Close()
	if got, _ := book.GetCellValue("明細", "A2"); got != "00123" {
		t.Errorf("A2 = %q", got)
	}

	files, text := 0, ""
	for i, m := range r.fake.messages {
		if !strings.HasSuffix(r.fake.paths[i], "/users/"+deliveryUser+"/messages") {
			t.Errorf("sent to %s", r.fake.paths[i])
		}
		if m["type"] == "file" && m["fileId"] == "f1" {
			files++
		}
		s, _ := m["text"].(string)
		text += s + "\n"
	}
	if files != 1 {
		t.Errorf("%d file messages, want 1", files)
	}
	if !strings.Contains(text, "做好了") {
		t.Errorf("the reply itself is missing: %q", text)
	}
	if strings.Contains(text, "host-home") || strings.Contains(text, filepath.Dir(r.base)) {
		t.Errorf("a host path reached the person: %q", text)
	}
	if strings.Contains(text, "沒有送出") || strings.Contains(text, "無法傳送") {
		t.Errorf("told that the file is missing: %q", text)
	}
}

func salesSheet() map[string]any {
	return map[string]any{"filename": "十二月 銷售", "sheets": []any{map[string]any{
		"name":    "明細",
		"columns": []any{map[string]any{"name": "編號", "kind": "text"}, map[string]any{"name": "金額", "kind": "number"}},
		"rows":    []any{[]any{"00123", "1234.5"}},
	}}}
}

var mediaInResult = regexp.MustCompile(`MEDIA:.+\.xlsx`)

// excelModel makes a file, sends it the way the tool's answer says, and then
// names the file's host path in its reply.
type excelModel struct {
	t    *testing.T
	base string
	step int
}

func (m *excelModel) Name() string         { return "scripted" }
func (m *excelModel) DefaultModel() string { return "scripted-1" }
func (m *excelModel) Chat(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	m.step++
	last := req.Messages[len(req.Messages)-1].Content
	switch m.step {
	case 1:
		return &providers.ChatResponse{FinishReason: "tool_calls", ToolCalls: []providers.ToolCall{
			{ID: "c1", Name: spreadsheetTool, Arguments: salesSheet()}}}, nil
	case 2:
		return &providers.ChatResponse{FinishReason: "tool_calls", ToolCalls: []providers.ToolCall{
			{ID: "c2", Name: "message", Arguments: map[string]any{"action": "send", "message": mediaInResult.FindString(last)}}}}, nil
	}
	if !strings.Contains(last, `"sent"`) {
		m.t.Errorf("the message tool answered: %s", last)
	}
	return &providers.ChatResponse{Content: "做好了：" + findSales(m.t, m.base), FinishReason: "stop"}, nil
}
func (m *excelModel) ChatStream(ctx context.Context, req providers.ChatRequest, _ func(providers.StreamChunk)) (*providers.ChatResponse, error) {
	return m.Chat(ctx, req)
}

func findSales(t *testing.T, base string) string {
	t.Helper()
	found := ""
	filepath.WalkDir(base, func(p string, d os.DirEntry, _ error) error {
		if d != nil && d.Name() == deliveryFile {
			found = p
		}
		return nil
	})
	if found == "" {
		t.Error("no file was made")
	}
	return found
}

// noSessions remembers nothing: one run needs no history.
type noSessions struct{ store.SessionStore }

func (noSessions) GetOrCreate(context.Context, string) *store.SessionData {
	return &store.SessionData{}
}
func (noSessions) Get(context.Context, string) *store.SessionData                     { return nil }
func (noSessions) AddMessage(context.Context, string, providers.Message)              {}
func (noSessions) GetHistory(context.Context, string) []providers.Message             { return nil }
func (noSessions) SetHistory(context.Context, string, []providers.Message)            {}
func (noSessions) GetSummary(context.Context, string) string                          { return "" }
func (noSessions) GetLabel(context.Context, string) string                            { return "" }
func (noSessions) SetLabel(context.Context, string, string)                           {}
func (noSessions) SetAgentInfo(context.Context, string, uuid.UUID, string)            {}
func (noSessions) Save(context.Context, string) error                                 { return nil }
func (noSessions) UpdateMetadata(context.Context, string, string, string, string)     {}
func (noSessions) AccumulateTokens(context.Context, string, int64, int64)             {}
func (noSessions) GetCompactionCount(context.Context, string) int                     { return 0 }
func (noSessions) GetMemoryFlushCompactionCount(context.Context, string) int          { return 0 }
func (noSessions) GetSessionMetadata(context.Context, string) map[string]string       { return nil }
func (noSessions) SetSessionMetadata(context.Context, string, map[string]string)      {}
func (noSessions) SetContextWindow(context.Context, string, int)                      {}
func (noSessions) GetContextWindow(context.Context, string) int                       { return 0 }
func (noSessions) SetLastPromptTokens(context.Context, string, int, int)              {}
func (noSessions) GetLastPromptTokens(context.Context, string) (tokens, msgCount int) { return 0, 0 }

func TestCreateSpreadsheet_ReachesThePersonFromTheAgentLoop(t *testing.T) {
	r := newDeliveryRig(t)
	loop := agent.NewLoop(agent.LoopConfig{
		ID: "helper", AgentUUID: uuid.New(), TenantID: store.MasterTenantID,
		Provider: &excelModel{t: t, base: r.base}, Model: "scripted-1",
		Workspace: filepath.Join(r.base, "helper"), DataDir: r.base,
		Sessions: noSessions{}, Tools: r.tools,
	})
	result, err := loop.Run(context.Background(), agent.RunRequest{
		SessionKey: deliverySession, UserID: deliveryUser, SenderID: deliveryUser, Channel: deliveryChannel,
		ChannelType: channels.TypeLineWorks, ChatID: deliveryUser, PeerKind: "direct",
		Message: "請給我 Excel", RunID: "r1", UserTurn: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reply := bus.OutboundMessage{Channel: deliveryChannel, ChatID: deliveryUser, Content: result.Content}
	appendResultToOutbound(&reply, result)
	r.bus.PublishOutbound(reply)
	r.wantDelivered(t)
}

type oneAgentStore struct {
	store.AgentStore
	agent store.AgentData
}

func (s *oneAgentStore) GetByIDUnscoped(context.Context, uuid.UUID) (*store.AgentData, error) {
	return &s.agent, nil
}

// bridgeCall calls a tool over HTTP, as a command line engine does.
func bridgeCall(t *testing.T, address, token, tool string, args map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args}})
	req, _ := http.NewRequest(http.MethodPost, address, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	text := string(raw)
	if _, after, ok := strings.Cut(text, "data:"); ok {
		text, _, _ = strings.Cut(after, "\n")
	}
	var out struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.Result.IsError || len(out.Result.Content) == 0 {
		t.Fatalf("%s answered %d: %s", tool, resp.StatusCode, raw)
	}
	return out.Result.Content[0].Text
}

func TestCreateSpreadsheet_ReachesThePersonThroughTheBridge(t *testing.T) {
	r := newDeliveryRig(t)
	dir := filepath.Join(r.base, "helper", deliveryUser)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	agents := &oneAgentStore{agent: store.AgentData{AgentKey: "helper", ToolsConfig: json.RawMessage(`{}`)}}
	bridge := mcpbridge.NewBridgeServer(r.tools, "test", r.bus, tools.NewPolicyEngine(&config.ToolsConfig{}), nil, nil, nil)
	listeners := gateway.NewBridgeSessionListeners(bridge, "secret", agents, nil)
	t.Cleanup(listeners.CloseAll)
	address, _, err := listeners.Start(gateway.ResolvedIdentity{
		AgentID: uuid.New(), UserID: deliveryUser, SenderID: deliveryUser, SenderVerified: true,
		Channel: deliveryChannel, ChannelType: channels.TypeLineWorks, ChatID: deliveryUser, PeerKind: "direct",
		Workspace: dir, SessionKey: deliverySession,
	})
	if err != nil {
		t.Fatal(err)
	}
	made := bridgeCall(t, address, "secret", spreadsheetTool, salesSheet())
	if strings.Contains(made, r.base) {
		t.Errorf("the tool told the assistant a host path: %s", made)
	}
	bridgeCall(t, address, "secret", "message", map[string]any{"action": "send", "message": mediaInResult.FindString(made)})

	file := findSales(t, r.base)
	r.bus.PublishOutbound(bus.OutboundMessage{Channel: deliveryChannel, ChatID: deliveryUser,
		Content: "做好了：" + file, MentionedFiles: []string{file}})
	r.wantDelivered(t)
}
