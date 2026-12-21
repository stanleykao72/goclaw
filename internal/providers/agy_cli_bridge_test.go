package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

// timeFarFuture is well past any idle TTL used in tests, so reapIdle evicts.
func timeFarFuture() time.Time { return time.Now().Add(24 * time.Hour) }

// assertBridgeConfigOnDisk parses the written mcp_config.json and asserts the
// goclaw-bridge entry has the expected http URL + Authorization bearer.
func assertBridgeConfigOnDisk(t *testing.T, path, wantURL, wantAuth string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config %s: %v", path, err)
	}
	var top struct {
		MCPServers map[string]struct {
			URL     string            `json:"url"`
			Type    string            `json:"type"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("parse config: %v\n%s", err, raw)
	}
	entry, ok := top.MCPServers["goclaw-bridge"]
	if !ok {
		t.Fatalf("no goclaw-bridge entry in %s: %s", path, raw)
	}
	if entry.URL != wantURL {
		t.Errorf("url = %q, want %q", entry.URL, wantURL)
	}
	if entry.Type != "http" {
		t.Errorf("type = %q, want http", entry.Type)
	}
	if entry.Headers["Authorization"] != wantAuth {
		t.Errorf("Authorization = %q, want %q", entry.Headers["Authorization"], wantAuth)
	}
}

// fakeBridgeListeners records the BridgeContext + sessionKey it was started with
// and hands back a canned URL plus a closer that counts how many times it ran.
// It never binds a real loopback port.
type fakeBridgeListeners struct {
	mu          sync.Mutex
	url         string
	startCalls  int
	gotBC       BridgeContext
	gotSession  string
	closerCalls int32
}

func (f *fakeBridgeListeners) StartForBridgeContext(bc BridgeContext, sessionKey string) (string, func() error, error) {
	f.mu.Lock()
	f.startCalls++
	f.gotBC = bc
	f.gotSession = sessionKey
	url := f.url
	if url == "" {
		url = "http://127.0.0.1:54321/mcp/bridge"
	}
	f.mu.Unlock()
	return url, func() error { atomic.AddInt32(&f.closerCalls, 1); return nil }, nil
}

func (f *fakeBridgeListeners) closes() int { return int(atomic.LoadInt32(&f.closerCalls)) }
func (f *fakeBridgeListeners) starts() int { f.mu.Lock(); defer f.mu.Unlock(); return f.startCalls }
func (f *fakeBridgeListeners) bridgeContext() BridgeContext {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotBC
}
func (f *fakeBridgeListeners) sessionKey() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotSession
}

// captureWriter records the servers map handed to writeBridgeConfig.
type captureWriter struct {
	mu      sync.Mutex
	calls   int
	servers []map[string]any
}

func (c *captureWriter) write(servers map[string]any) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.servers = append(c.servers, servers)
	return "/tmp/fake/mcp_config.json", nil
}

func (c *captureWriter) last() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.servers) == 0 {
		return nil
	}
	return c.servers[len(c.servers)-1]
}

// bridgeChatReq builds a ChatRequest carrying the full set of Opt* bridge keys.
func bridgeChatReq(sessionKey, user string) ChatRequest {
	return ChatRequest{
		Messages: []Message{{Role: "user", Content: user}},
		Options: map[string]any{
			OptSessionKey:  sessionKey,
			OptAgentID:     "11111111-1111-1111-1111-111111111111",
			OptUserID:      "user-42",
			OptTenantID:    "22222222-2222-2222-2222-222222222222",
			OptChannel:     "lineworks-bot",
			OptChatID:      "chat-7",
			OptPeerKind:    "group",
			OptWorkspace:   "/ws/abc",
			OptLocalKey:    "lk-1",
			OptSenderID:    "sender-9",
			OptChannelType: "lineworks",
		},
	}
}

// On session create with a bridge wired, the provider must:
//   - build a BridgeContext from the request Options Opt* keys,
//   - call StartForBridgeContext with that context + the session key,
//   - write a goclaw-bridge entry containing the returned URL + bearer BEFORE launch.
func TestAgyCLI_Bridge_StartAndConfigOnCreate(t *testing.T) {
	ff := &fakeFactory{}
	br := &fakeBridgeListeners{url: "http://127.0.0.1:40001/mcp/bridge"}
	cw := &captureWriter{}
	p := newTestProvider(t, ff,
		withAgyCLIWriteBridgeConfig(cw.write),
		WithAgyCLIBridge(br, "gw-secret"),
	)

	if _, err := p.Chat(context.Background(), bridgeChatReq("sk-1", "hi")); err != nil {
		t.Fatalf("chat: %v", err)
	}

	// Start called exactly once with the identity from Options + the session key.
	if br.starts() != 1 {
		t.Fatalf("StartForBridgeContext calls = %d, want 1", br.starts())
	}
	if br.sessionKey() != "sk-1" {
		t.Errorf("session key passed to bridge = %q, want sk-1", br.sessionKey())
	}
	bc := br.bridgeContext()
	if bc.AgentID != "11111111-1111-1111-1111-111111111111" {
		t.Errorf("bc.AgentID = %q", bc.AgentID)
	}
	if bc.UserID != "user-42" || bc.TenantID != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("bc user/tenant = %q/%q", bc.UserID, bc.TenantID)
	}
	if bc.Channel != "lineworks-bot" || bc.ChatID != "chat-7" || bc.PeerKind != "group" {
		t.Errorf("bc channel/chat/peer = %q/%q/%q", bc.Channel, bc.ChatID, bc.PeerKind)
	}
	if bc.Workspace != "/ws/abc" || bc.LocalKey != "lk-1" {
		t.Errorf("bc workspace/localKey = %q/%q", bc.Workspace, bc.LocalKey)
	}
	if bc.SenderID != "sender-9" || bc.ChannelType != "lineworks" {
		t.Errorf("bc sender/channelType = %q/%q", bc.SenderID, bc.ChannelType)
	}

	// The bridge entry must be written exactly once, BEFORE the session launch.
	if cw.calls != 1 {
		t.Fatalf("writeBridgeConfig calls = %d, want 1", cw.calls)
	}
	servers := cw.last()
	entry, ok := servers[ff.optsSeen[0].BridgeServer].(map[string]any)
	if !ok {
		t.Fatalf("no bridge entry written; got %v", servers)
	}
	if entry["url"] != "http://127.0.0.1:40001/mcp/bridge" {
		t.Errorf("bridge url = %v, want the URL Start returned", entry["url"])
	}
	if entry["type"] != "http" {
		t.Errorf("bridge type = %v, want http", entry["type"])
	}
	headers, ok := entry["headers"].(map[string]any)
	if !ok {
		t.Fatalf("no headers in bridge entry; got %v", entry)
	}
	if headers["Authorization"] != "Bearer gw-secret" {
		t.Errorf("Authorization = %v, want Bearer gw-secret", headers["Authorization"])
	}
	// Variant 2: no per-user identity headers in the (shared) global config entry.
	for _, k := range []string{"X-Agent-ID", "X-User-ID", "X-Tenant-ID", "X-Sender-ID", "X-Channel-Type"} {
		if _, present := headers[k]; present {
			t.Errorf("identity header %q leaked into shared config entry", k)
		}
	}

	// The config write must happen before the session is launched.
	if ff.count() != 1 {
		t.Fatalf("session not launched once: count=%d", ff.count())
	}
}

// On Close the per-session bridge listener closer must run.
func TestAgyCLI_Bridge_CloserRunsOnClose(t *testing.T) {
	ff := &fakeFactory{}
	br := &fakeBridgeListeners{}
	p := NewAgyCLIProvider("agy",
		WithAgyCLIWorkDir(t.TempDir()),
		withAgyCLISessionFactory(ff.make),
		withAgyCLIWriteBridgeConfig((&captureWriter{}).write),
		WithAgyCLIBridge(br, "tok"),
	)
	if _, err := p.Chat(context.Background(), bridgeChatReq("sk", "q")); err != nil {
		t.Fatalf("chat: %v", err)
	}
	if br.closes() != 0 {
		t.Fatalf("closer ran before Close: %d", br.closes())
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if br.closes() != 1 {
		t.Errorf("bridge closer ran %d times on Close, want 1", br.closes())
	}
	// Idempotent: second Close must not re-run the closer.
	_ = p.Close()
	if br.closes() != 1 {
		t.Errorf("bridge closer ran %d times after 2x Close, want 1", br.closes())
	}
}

// Ephemeral (empty session key) session: bridge listener is created and torn down
// at the end of the single call.
func TestAgyCLI_Bridge_EphemeralCloserRuns(t *testing.T) {
	ff := &fakeFactory{}
	br := &fakeBridgeListeners{}
	p := NewAgyCLIProvider("agy",
		WithAgyCLIWorkDir(t.TempDir()),
		withAgyCLISessionFactory(ff.make),
		withAgyCLIWriteBridgeConfig((&captureWriter{}).write),
		WithAgyCLIBridge(br, "tok"),
	)
	t.Cleanup(func() { _ = p.Close() })

	if _, err := p.Chat(context.Background(), bridgeChatReq("", "q")); err != nil {
		t.Fatalf("chat: %v", err)
	}
	if br.starts() != 1 {
		t.Errorf("bridge starts = %d, want 1", br.starts())
	}
	if br.closes() != 1 {
		t.Errorf("ephemeral bridge closer ran %d times, want 1 (torn down at call end)", br.closes())
	}
}

// Idle eviction must tear down the per-session bridge listener too.
func TestAgyCLI_Bridge_CloserRunsOnReap(t *testing.T) {
	ff := &fakeFactory{}
	br := &fakeBridgeListeners{}
	p := newTestProvider(t, ff,
		withAgyCLIWriteBridgeConfig((&captureWriter{}).write),
		WithAgyCLIBridge(br, "tok"),
	)
	if _, err := p.Chat(context.Background(), bridgeChatReq("idle", "q")); err != nil {
		t.Fatalf("chat: %v", err)
	}
	p.reapIdle(timeFarFuture())
	if br.closes() != 1 {
		t.Errorf("reaped bridge closer ran %d times, want 1", br.closes())
	}
}

// Reused session: the bridge listener is minted only on creation, not per turn.
func TestAgyCLI_Bridge_StartOncePerSession(t *testing.T) {
	ff := &fakeFactory{}
	br := &fakeBridgeListeners{}
	p := newTestProvider(t, ff,
		withAgyCLIWriteBridgeConfig((&captureWriter{}).write),
		WithAgyCLIBridge(br, "tok"),
	)
	for i := 0; i < 3; i++ {
		if _, err := p.Chat(context.Background(), bridgeChatReq("same", "q")); err != nil {
			t.Fatalf("chat %d: %v", i, err)
		}
	}
	if br.starts() != 1 {
		t.Errorf("bridge started %d times for one reused session, want 1", br.starts())
	}
}

// No bridge wired => prior behaviour: no Start, no config write, sessions still work.
func TestAgyCLI_Bridge_NilBridgeNoOp(t *testing.T) {
	ff := &fakeFactory{}
	cw := &captureWriter{}
	p := newTestProvider(t, ff, withAgyCLIWriteBridgeConfig(cw.write))
	if _, err := p.Chat(context.Background(), bridgeChatReq("sk", "q")); err != nil {
		t.Fatalf("chat: %v", err)
	}
	if cw.calls != 0 {
		t.Errorf("writeBridgeConfig called %d times with nil bridge, want 0", cw.calls)
	}
	if ff.count() != 1 {
		t.Errorf("session not created: %d", ff.count())
	}
}

// Interface compliance: the package interface is what the provider stores.
func TestAgyCLI_Bridge_InterfaceUsed(t *testing.T) {
	var _ AgyBridgeListeners = (*fakeBridgeListeners)(nil)
}

// MergeAgyMCPConfig writes the {url,type:http,headers} shape into an
// AGY_CONFIG_DIR temp dir (never touching real ~/.gemini).
func TestAgyCLI_Bridge_MergeWritesHTTPShape(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGY_CONFIG_DIR", dir)

	servers := agycli.BuildAgyBridgeServers("goclaw-bridge", "http://127.0.0.1:40002/mcp/bridge", "gw-secret")
	path, err := agycli.MergeAgyMCPConfig(servers)
	if err != nil {
		t.Fatalf("MergeAgyMCPConfig: %v", err)
	}
	if path == "" {
		t.Fatal("MergeAgyMCPConfig returned empty path")
	}
	assertBridgeConfigOnDisk(t, path, "http://127.0.0.1:40002/mcp/bridge", "Bearer gw-secret")
}

// A call that names no agent (summary, title, classification, subagent) gets no
// bridge at all, with a session or without, and no rule that allows one. The
// file agy reads for every session is left alone.
func TestAgyCLI_Bridge_NotWithoutAnAgent(t *testing.T) {
	for _, agentID := range []any{nil, "", "00000000-0000-0000-0000-000000000000", "not-an-id"} {
		for _, key := range []string{"", "sk"} {
			p, opened, _ := scriptedAgy(t, agycli.TurnResult{Answer: "ok"})
			br, cw := &fakeBridgeListeners{}, &captureWriter{}
			p.writeBridgeConfig = cw.write
			p.SetBridge(br, "tok")
			req := bridgeChatReq(key, "q")
			req.Options[OptAgentID] = agentID
			if _, err := p.Chat(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if br.starts() != 0 || (*opened)[0].BridgeServer != "" || cw.calls != 0 {
				t.Errorf("agent=%v key=%q: starts=%d bridge=%q written=%v", agentID, key, br.starts(), (*opened)[0].BridgeServer, cw.last())
			}
		}
	}
}

// Writing the shared file and starting the agy that reads it are one step:
// another session's write in between would hand it that person's bridge.
func TestAgyCLI_Bridge_LaunchesOneAtATime(t *testing.T) {
	p, _, _ := scriptedAgy(t, agycli.TurnResult{Answer: "ok"})
	var mu sync.Mutex
	launching, overlapped := false, false
	p.writeBridgeConfig = func(map[string]any) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		overlapped = overlapped || launching
		launching = true
		return "", nil
	}
	launch := p.newSession
	p.newSession = func(ctx context.Context, o agycli.SessionOptions) (agySession, error) {
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		launching = false
		return launch(ctx, o)
	}
	p.SetBridge(&fakeBridgeListeners{}, "tok")
	var wg sync.WaitGroup
	for _, key := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = p.Chat(context.Background(), bridgeChatReq(key, "q")) }()
	}
	wg.Wait()
	if overlapped {
		t.Error("a session wrote the shared file while another was starting")
	}
}

func TestAgyCLI_Bridge_MergeRemovesEntry(t *testing.T) {
	t.Setenv("AGY_CONFIG_DIR", t.TempDir())
	if path, err := agycli.MergeAgyMCPConfig(nil); err != nil || path != "" {
		t.Errorf("nothing to remove: %q %v", path, err)
	}
	_, _ = agycli.MergeAgyMCPConfig(map[string]any{"mine": map[string]any{"command": "x"}})
	_, _ = agycli.MergeAgyMCPConfig(agycli.BuildAgyBridgeServers("goclaw-bridge", "http://127.0.0.1:1/mcp/bridge", "t"))
	path, err := agycli.MergeAgyMCPConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var top struct {
		MCPServers map[string]any `json:"mcpServers"`
	}
	if json.Unmarshal(raw, &top) != nil || len(top.MCPServers) != 1 || top.MCPServers["mine"] == nil {
		t.Errorf("left: %s", raw)
	}
}

// A subagent has no session but names its caller: it gets the bridge as that
// caller, marked as a subagent.
func TestAgyCLI_Bridge_SubagentActsForItsCaller(t *testing.T) {
	bl := &fakeBridgeListeners{url: "http://127.0.0.1:1/mcp/bridge"}
	ff := &fakeFactory{}
	p := newTestProvider(t, ff)
	p.SetBridge(bl, "tok")
	p.writeBridgeConfig = func(map[string]any) (string, error) { return "", nil }
	agent := "11111111-1111-1111-1111-111111111111"
	req := chatReq("", "", "work")
	req.Options = map[string]any{OptSideEffects: true, OptCallerIdentity: map[string]any{OptAgentID: agent, OptUserID: "u1", OptChatID: "c1"}}
	if _, err := p.Chat(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if bl.gotBC != (BridgeContext{AgentID: agent, UserID: "u1", ChatID: "c1", Subagent: true}) || ff.optsSeen[0].BridgeServer == "" {
		t.Errorf("identity=%+v options=%+v", bl.gotBC, ff.optsSeen[0])
	}
}

// Two sessions may start together and agy may read the shared file late, so a
// session can find another person's bridge there. It must not be one it may use.
func TestAgyCLI_Bridge_OtherSessionsBridgeIsNotAllowed(t *testing.T) {
	t.Setenv("AGY_CONFIG_DIR", t.TempDir())
	p, _, _ := scriptedAgy(t, agycli.TurnResult{Answer: "ok"})
	p.writeBridgeConfig = agycli.MergeAgyMCPConfig
	bl := &urlPerKey{}
	p.SetBridge(bl, "tok")
	var mu sync.Mutex
	var late sync.WaitGroup
	others, own := 0, map[string]string{}
	launch := p.newSession
	p.newSession = func(ctx context.Context, o agycli.SessionOptions) (agySession, error) {
		read := func() map[string]string {
			raw, _ := os.ReadFile(agycli.AgyMCPConfigPath())
			var top struct {
				Servers map[string]struct{ URL string } `json:"mcpServers"`
			}
			_ = json.Unmarshal(raw, &top)
			found := map[string]string{}
			for name, s := range top.Servers {
				found[name] = s.URL
			}
			return found
		}
		mine := read()[o.BridgeServer]
		mu.Lock()
		own[o.Workdir] = mine
		mu.Unlock()
		if mine == "" {
			t.Errorf("no bridge for %s", o.BridgeServer)
		}
		late.Add(1)
		go func() {
			defer late.Done()
			time.Sleep(50 * time.Millisecond)
			found := read()
			mu.Lock()
			defer mu.Unlock()
			if len(found) != 1 {
				t.Errorf("entries of earlier sessions pile up: %v", found)
			}
			if url, ok := found[o.BridgeServer]; ok && url != mine {
				t.Errorf("%s leads to another session's bridge", o.BridgeServer)
			} else if !ok {
				others++
			}
		}()
		return launch(ctx, o)
	}
	var wg sync.WaitGroup
	for _, key := range []string{"a", "b", "c", "", ""} {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = p.Chat(context.Background(), bridgeChatReq(key, "q")) }()
	}
	wg.Wait()
	late.Wait()
	if others == 0 {
		t.Error("no session read the file late: nothing was tested")
	}
}

type urlPerKey struct{ n atomic.Int32 }

func (u *urlPerKey) StartForBridgeContext(BridgeContext, string) (string, func() error, error) {
	return fmt.Sprintf("http://127.0.0.1:%d/mcp/bridge", 40000+u.n.Add(1)), func() error { return nil }, nil
}

// blockedLaunches has every launch wait until open is called, and tells who
// started, by work directory.
func blockedLaunches(t *testing.T, p *AgyCLIProvider) (started func() []string, open func()) {
	var mu sync.Mutex
	var dirs []string
	gate := make(chan struct{})
	p.newSession = func(_ context.Context, o agycli.SessionOptions) (agySession, error) {
		mu.Lock()
		dirs = append(dirs, o.Workdir)
		mu.Unlock()
		<-gate
		return scriptedAgySession{agycli.TurnResult{Answer: "ok"}, new(int)}, nil
	}
	p.writeBridgeConfig = func(map[string]any) (string, error) { return "", nil }
	p.SetBridge(&urlPerKey{}, "tok")
	open = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	return func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(dirs) }, open
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("never happened: " + what)
		}
	}
}

// The wait for other launches ends, with the message known as unsent.
func TestAgyCLI_LaunchWaitIsLimited(t *testing.T) {
	old := launchWait
	launchWait = 100 * time.Millisecond
	t.Cleanup(func() { launchWait = old })
	p, _, _ := scriptedAgy(t, agycli.TurnResult{Answer: "ok"})
	started, open := blockedLaunches(t, p)
	first := make(chan error, 1)
	go func() { _, err := p.Chat(context.Background(), bridgeChatReq("a", "q")); first <- err }()
	waitFor(t, "the first launch", func() bool { return len(started()) == 1 })
	began := time.Now()
	_, err := p.Chat(context.Background(), bridgeChatReq("b", "q"))
	if !IsAgyNoReply(err) || !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 3*time.Second {
		t.Errorf("err=%v after %v", err, time.Since(began))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Chat(ctx, bridgeChatReq("c", "q")); IsAgyNoReply(err) || !errors.Is(err, context.Canceled) {
		t.Errorf("given up by the caller: err=%v", err)
	}
	open()
	if err := <-first; err != nil {
		t.Error(err)
	}
	if _, err := p.Chat(context.Background(), bridgeChatReq("b", "q")); err != nil {
		t.Errorf("the line is not free again: %v", err)
	}
}

// Summaries and titles neither wait for a person's launch nor make one wait;
// subagents are passed by it, all but one.
func TestAgyCLI_BackgroundCallsDoNotHoldUpAConversation(t *testing.T) {
	p, _, _ := scriptedAgy(t, agycli.TurnResult{Answer: "ok"})
	started, open := blockedLaunches(t, p)
	var wg sync.WaitGroup
	chat := func(req ChatRequest) {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = p.Chat(context.Background(), req) }()
	}
	background := func() ChatRequest { return chatReq("", "", "title?") }
	chat(background())
	chat(background())
	waitFor(t, "two background calls at once", func() bool { return len(started()) == 2 })
	if d := started(); d[0] == d[1] {
		t.Error("two calls at once share a work directory")
	}
	chat(bridgeChatReq("person", "q"))
	waitFor(t, "a conversation beside them", func() bool { return len(started()) == 3 })
	open()
	wg.Wait()
	// Given back: no directory is added by calls one after the other.
	seen := len(slices.Compact(slices.Sorted(slices.Values(started()))))
	for range 3 {
		_, _ = p.Chat(context.Background(), background())
	}
	if now := len(slices.Compact(slices.Sorted(slices.Values(started())))); now != seen {
		t.Errorf("work directories grow from %d to %d", seen, now)
	}

	// One launch running, three subagents waiting, then a person: the person is
	// second or third, not fifth.
	p.launching <- struct{}{}
	before := len(started())
	for range 3 {
		chat(bridgeChatReq("", "work"))
	}
	waitFor(t, "a subagent in line", func() bool { return len(p.subagentLaunch) == 1 })
	time.Sleep(50 * time.Millisecond)
	chat(bridgeChatReq("second person", "q"))
	time.Sleep(50 * time.Millisecond)
	<-p.launching
	wg.Wait()
	if at := slices.IndexFunc(started()[before:], func(d string) bool { return strings.Contains(d, "second") }); at < 0 || at > 1 {
		t.Errorf("the person was launched as number %d", at+1)
	}
}
