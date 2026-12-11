package providers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// G18/G21: the cold preamble and the new message are joined into ONE argv string
// (claude-cli without images, grok-cli "-p"). Linux caps a single argv string at
// MAX_ARG_STRLEN = 131,072 BYTES, so every limit here is in bytes (not runes: a
// Chinese character is 3 bytes). Limits: preamble + new message <= 96 KiB in
// total, one tool result <= 8 KiB. Dropping is per turn (oldest first), never
// per message, so no orphan "tool:" result is left without its user message.

const (
	wantArgvMax       = 98304 // 96 KiB
	wantToolResultMax = 8192  // 8 KiB
)

func cjk(bytes int) string { // exactly `bytes` bytes: 3-byte runes plus ASCII padding
	return strings.Repeat("中", bytes/3) + strings.Repeat("a", bytes%3)
}

func TestColdSeedToolResultLimitIsInBytesAndRuneSafe(t *testing.T) {
	build := func(content string) string {
		return buildColdSeedPreamble([]Message{
			{Role: "user", Content: "go"},
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "t1", Name: "big_tool"}}},
			{Role: "tool", ToolCallID: "t1", Content: content},
		})
	}
	at := build(cjk(wantToolResultMax))
	if !strings.Contains(at, cjk(wantToolResultMax)) || strings.Contains(at, "…[truncated]") {
		t.Fatal("a tool result of exactly 8192 bytes must be kept whole and unmarked")
	}
	// A leading ASCII byte shifts the rune boundaries so that the byte-exact cut
	// point falls inside a 3-byte character.
	overContent := "a" + cjk(wantToolResultMax)
	over := build(overContent)
	if strings.Contains(over, overContent) || !strings.Contains(over, "…[truncated]") {
		t.Fatal("a tool result of 8193 bytes must be cut and marked")
	}
	if !utf8.ValidString(over) {
		t.Fatal("the cut landed inside a multi-byte character")
	}
	// The cut tool result (marker included) stays within the per-result limit.
	start := strings.Index(over, "tool: ")
	end := strings.Index(over[start:], "\n\n")
	if got := end - len("tool: "); got > wantToolResultMax {
		t.Fatalf("truncated tool result is %d bytes, want <= %d", got, wantToolResultMax)
	}
	if !strings.Contains(over, "[called tools: big_tool]") {
		t.Fatal("the tool-name line must survive")
	}
	if huge := build(strings.Repeat("中", 1<<20)); len(huge) > wantArgvMax || !utf8.ValidString(huge) {
		t.Fatalf("preamble with a huge tool result is %d bytes / valid=%v", len(huge), utf8.ValidString(huge))
	}
}

func TestColdSeedUserMsgTotalLimitBoundaryInBytes(t *testing.T) {
	const q = "Q"
	build := func(filler int) string {
		out, err := coldSeedUserMsg([]Message{
			{Role: "user", Content: "OLDEST-TURN"},
			{Role: "assistant", Content: "old answer"},
			{Role: "user", Content: "NEWEST-" + cjk(filler)},
		}, q, true)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	fixed := len(build(1)) - 1 // grows one byte per filler byte while under the limit
	exact := build(wantArgvMax - fixed)
	if len(exact) != wantArgvMax {
		t.Fatalf("test setup: result is %d bytes, want exactly %d", len(exact), wantArgvMax)
	}
	if !strings.Contains(exact, "OLDEST-TURN") || strings.Contains(exact, "[older turns omitted]") {
		t.Fatal("preamble + message of exactly 96 KiB must be kept whole")
	}
	over := build(wantArgvMax - fixed + 1)
	if strings.Contains(over, "OLDEST-TURN") || !strings.Contains(over, "[older turns omitted]") {
		t.Fatal("one byte over must drop the oldest turn and say so")
	}
	if !strings.Contains(over, "NEWEST-") || !strings.HasSuffix(over, q) {
		t.Fatal("the newest turn and the new message must be kept")
	}
	if len(over) > wantArgvMax || !utf8.ValidString(over) {
		t.Fatalf("result is %d bytes (valid=%v), want <= %d and valid UTF-8", len(over), utf8.ValidString(over), wantArgvMax)
	}
}

func TestColdSeedUserMsgTooLargeIsAnExplicitErrorWithoutContent(t *testing.T) {
	turns := []Message{{Role: "user", Content: "earlier"}}
	if out, err := coldSeedUserMsg(turns, strings.Repeat("q", wantArgvMax), true); err != nil || out != strings.Repeat("q", wantArgvMax) {
		t.Fatalf("a message of exactly 96 KiB takes no preamble and is not an error (err=%v, len=%d)", err, len(out))
	}
	big := "SECRET-" + strings.Repeat("q", wantArgvMax)
	_, err := coldSeedUserMsg(turns, big, true)
	if !errors.Is(err, ErrCLIMessageTooLarge) {
		t.Fatalf("err = %v, want ErrCLIMessageTooLarge", err)
	}
	if strings.Contains(err.Error(), "SECRET-") || strings.Contains(err.Error(), "qqqq") {
		t.Fatalf("the error must not carry the message content: %q", err.Error())
	}
	// Stdin delivery (images) has no argv limit: the message itself is not refused.
	if _, err := coldSeedUserMsg(turns, big, false); err != nil {
		t.Fatalf("a message sent over stdin must not be refused: %v", err)
	}
}

func TestColdSeedDropsWholeTurnsOldestFirst(t *testing.T) {
	turn := func(n string) []Message {
		msgs := []Message{{Role: "user", Content: "TURN" + n + "-USER"}}
		for i := 0; i < 5; i++ {
			id := "t" + n + string(rune('0'+i))
			msgs = append(msgs,
				Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "tool_" + n}}},
				Message{Role: "tool", ToolCallID: id, Content: "TURN" + n + "-RES-" + string(rune('0'+i)) + "-" + strings.Repeat("r", 7000)})
		}
		return msgs
	}
	var all []Message
	for _, n := range []string{"1", "2", "3"} { // ~35 KB each: 3 turns do not fit, 2 do
		all = append(all, turn(n)...)
	}
	got := buildColdSeedPreamble(all)
	if len(got) > wantArgvMax {
		t.Fatalf("preamble is %d bytes, want <= %d", len(got), wantArgvMax)
	}
	for _, n := range []string{"1", "2", "3"} {
		hasUser := strings.Contains(got, "TURN"+n+"-USER")
		for i := 0; i < 5; i++ {
			if res := strings.Contains(got, "TURN"+n+"-RES-"+string(rune('0'+i))); res != hasUser {
				t.Fatalf("turn %s: user message present=%v but result %d present=%v (orphaned or half-dropped turn)", n, hasUser, i, res)
			}
		}
	}
	if strings.Contains(got, "TURN1-USER") || !strings.Contains(got, "TURN2-USER") || !strings.Contains(got, "TURN3-USER") {
		t.Fatal("want the oldest turn dropped and the two newest kept whole")
	}
	if !strings.Contains(got, "[older turns omitted]") {
		t.Fatal("omission must be marked")
	}
}

func TestColdSeedNewestTurnOverTheLimitIsCutInsideTheTurn(t *testing.T) {
	msgs := []Message{{Role: "user", Content: "BIGTURN-USER do the thing"}}
	for i := 0; i < 20; i++ {
		id := "t" + string(rune('a'+i))
		msgs = append(msgs,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "tool_x"}}},
			Message{Role: "tool", ToolCallID: id, Content: "BIGTURN-RES-" + string(rune('a'+i)) + "-" + strings.Repeat("中", 2000)})
	}
	got := buildColdSeedPreamble(msgs)
	if len(got) > wantArgvMax || !utf8.ValidString(got) {
		t.Fatalf("preamble is %d bytes (valid=%v), want <= %d and valid UTF-8", len(got), utf8.ValidString(got), wantArgvMax)
	}
	if !strings.Contains(got, "BIGTURN-USER") || !strings.Contains(got, "BIGTURN-RES-"+string(rune('a'+19))) {
		t.Fatal("want the turn's user message and its LATEST tool result kept")
	}
	if strings.Contains(got, "BIGTURN-RES-a-") {
		t.Fatal("the earliest results of an oversized turn should be the ones dropped")
	}
}

func TestColdSeedManyTurnsKeepsNewest(t *testing.T) {
	var turns []Message
	for i := 0; i < 200; i++ {
		turns = append(turns, Message{Role: "user", Content: "turn-" + strings.Repeat("z", 1000) + "-end-" + string(rune('A'+i%26)) + "-" + string(rune('0'+i/100)) + string(rune('0'+i/10%10)) + string(rune('0'+i%10))})
	}
	got := buildColdSeedPreamble(turns)
	if len(got) > wantArgvMax {
		t.Fatalf("preamble is %d bytes, want <= %d", len(got), wantArgvMax)
	}
	if !strings.Contains(got, "-end-"+string(rune('A'+199%26))+"-199") || strings.Contains(got, "-end-A-000") || !strings.Contains(got, "[older turns omitted]") {
		t.Fatal("want newest turn kept, oldest dropped, omission marked")
	}
}

// G26: cutting inside an oversized turn must (a) keep an assistant tool call
// together with its results (never start with an orphan "tool:" result) and (b)
// stay within the limit for EVERY budget, including tiny ones where the user
// message gets only a few bytes. Sweep the budget instead of guessing edges.
func TestColdSeedInTurnCutKeepsStepsTogetherAndNeverExceedsTheLimit(t *testing.T) {
	msgs := []Message{{Role: "user", Content: "TURNUSER " + cjk(120)}}
	for k := 0; k < 6; k++ {
		id := "t" + string(rune('0'+k))
		msgs = append(msgs,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "tool_" + string(rune('0'+k))}}},
			Message{Role: "tool", ToolCallID: id, Content: "RES-" + string(rune('0'+k)) + "-" + cjk(300)})
	}
	sawCut := false
	for maxBytes := 150; maxBytes <= 2600; maxBytes++ {
		got := buildColdSeedPreambleWithin(msgs, maxBytes)
		if got == "" {
			continue // no room for any replay: the caller sends the message alone
		}
		if len(got) > maxBytes {
			t.Fatalf("maxBytes=%d: preamble is %d bytes", maxBytes, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("maxBytes=%d: invalid UTF-8 (cut inside a character)", maxBytes)
		}
		if strings.Contains(got, "[earlier steps of this turn omitted]") {
			sawCut = true
		}
		for k := 0; k < 6; k++ {
			if strings.Contains(got, "RES-"+string(rune('0'+k))+"-") && !strings.Contains(got, "[called tools: tool_"+string(rune('0'+k))+"]") {
				t.Fatalf("maxBytes=%d: tool result %d kept without its tool call (orphan):\n%s", maxBytes, k, got)
			}
		}
	}
	if !sawCut {
		t.Fatal("test setup: the in-turn cut was never exercised")
	}
}

// The common path (short history) is unchanged byte for byte.
func TestColdSeedPreambleShortConversationUnchanged(t *testing.T) {
	got := buildColdSeedPreamble([]Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "hello"},
	})
	want := "[Conversation so far in this session, replayed because the session was restarted. Use it as context; do not respond to it directly.]\n\n" +
		"User: hi\n\nAssistant: hello\n\n" +
		"[End of replayed history. Now respond to the new message below.]\n\n"
	if got != want {
		t.Fatalf("short preamble changed:\n%q\nwant\n%q", got, want)
	}
}

// A too-large message must be refused BEFORE the CLI is started (exec would
// fail with E2BIG), through the real provider.
func TestClaudeCLIChatRefusesAnOversizedMessageWithoutRunningTheCLI(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	script := "#!/bin/sh\ntouch " + marker + "\necho '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"ok\",\"usage\":{}}'\n"
	cli := filepath.Join(dir, "claude")
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCLAW_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("HOME", t.TempDir())
	p := NewClaudeCLIProvider(cli, WithClaudeCLIWorkDir(t.TempDir()))
	_, err := p.Chat(context.Background(), ChatRequest{
		Model:    "sonnet",
		Messages: []Message{{Role: "system", Content: "s"}, {Role: "user", Content: strings.Repeat("a", wantArgvMax+1)}},
		Options:  map[string]any{OptSessionKey: "agent:a:lw:group:C1"},
	})
	if !errors.Is(err, ErrCLIMessageTooLarge) {
		t.Fatalf("err = %v, want ErrCLIMessageTooLarge", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("the CLI was started for an oversized message")
	}
}

// G22: a WARM session (--resume) sends only the new message, but it still goes
// through argv, so the same byte limit applies; and images (stdin) are exempt.
func TestWarmSessionOversizedMessageIsRefusedBeforeExec(t *testing.T) {
	big := strings.Repeat("a", wantArgvMax+1)
	chatReq := func() ChatRequest {
		return ChatRequest{
			Model:    "sonnet",
			Messages: []Message{{Role: "system", Content: "s"}, {Role: "user", Content: big}},
			Options:  map[string]any{OptSessionKey: "agent:a:lw:group:C1"},
		}
	}
	setup := func(t *testing.T, script string) (cli, marker, home string) {
		dir := t.TempDir()
		marker = filepath.Join(dir, "ran")
		cli = filepath.Join(dir, "cli")
		body := "#!/bin/sh\ntouch " + marker + "\n" + script + "\n"
		if err := os.WriteFile(cli, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		home = t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("GOCLAW_DATA_DIR", filepath.Join(dir, "data"))
		return
	}
	ran := func(marker string) bool { _, err := os.Stat(marker); return err == nil }

	t.Run("claude", func(t *testing.T) {
		cli, marker, home := setup(t, `echo '{"type":"result","subtype":"success","is_error":false,"result":"ok","usage":{}}'`)
		work := t.TempDir()
		p := NewClaudeCLIProvider(cli, WithClaudeCLIWorkDir(work))
		wd := p.ensureWorkDir("agent:a:lw:group:C1")
		resolved, _ := filepath.EvalSymlinks(wd)
		proj := filepath.Join(home, ".claude", "projects", claudeProjectPathEncoder.ReplaceAllString(resolved, "-"))
		if err := os.MkdirAll(proj, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proj, deriveSessionUUID("agent:a:lw:group:C1").String()+".jsonl"), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !sessionFileExists(wd, deriveSessionUUID("agent:a:lw:group:C1")) {
			t.Fatal("test setup: the session is not warm")
		}
		if _, err := p.Chat(context.Background(), chatReq()); !errors.Is(err, ErrCLIMessageTooLarge) {
			t.Fatalf("Chat err = %v, want ErrCLIMessageTooLarge", err)
		}
		if _, err := p.ChatStream(context.Background(), chatReq(), func(StreamChunk) {}); !errors.Is(err, ErrCLIMessageTooLarge) {
			t.Fatalf("ChatStream err = %v, want ErrCLIMessageTooLarge", err)
		}
		if ran(marker) {
			t.Fatal("the CLI was started for an oversized warm-session message")
		}
	})

	t.Run("claude with images over stdin is not limited", func(t *testing.T) {
		cli, marker, _ := setup(t, `cat >/dev/null; echo '{"type":"result","subtype":"success","is_error":false,"result":"ok","usage":{}}'`)
		p := NewClaudeCLIProvider(cli, WithClaudeCLIWorkDir(t.TempDir()))
		req := chatReq()
		req.Messages[1].Images = []ImageContent{{MimeType: "image/png", Data: "iVBORw0KGgo="}}
		_, err := p.Chat(context.Background(), req)
		if errors.Is(err, ErrCLIMessageTooLarge) {
			t.Fatal("a message sent over stdin (images) must not be refused for its size")
		}
		if !ran(marker) {
			t.Fatalf("the CLI should have run for an image message (err=%v)", err)
		}
	})

	t.Run("grok", func(t *testing.T) {
		cli, marker, home := setup(t, `echo '{}'`)
		p := NewGrokCLIProvider(cli, WithGrokCLIWorkDir(t.TempDir()))
		wd := p.ensureWorkDir("agent:a:lw:group:C1")
		abs, _ := filepath.EvalSymlinks(wd)
		sess := filepath.Join(home, ".grok", "sessions", grokEncodeCWD(abs), deriveSessionUUID("agent:a:lw:group:C1").String())
		if err := os.MkdirAll(sess, 0o755); err != nil {
			t.Fatal(err)
		}
		if !grokSessionExists(wd, deriveSessionUUID("agent:a:lw:group:C1")) {
			t.Fatal("test setup: the grok session is not warm")
		}
		if _, err := p.Chat(context.Background(), chatReq()); !errors.Is(err, ErrCLIMessageTooLarge) {
			t.Fatalf("Chat err = %v, want ErrCLIMessageTooLarge", err)
		}
		if _, err := p.ChatStream(context.Background(), chatReq(), func(StreamChunk) {}); !errors.Is(err, ErrCLIMessageTooLarge) {
			t.Fatalf("ChatStream err = %v, want ErrCLIMessageTooLarge", err)
		}
		if ran(marker) {
			t.Fatal("grok was started for an oversized warm-session message")
		}
	})
}

// A candidate's "too large" error must stay recognisable after the failover
// summary wraps it, or the user would get the generic "try again" text.
func TestFailoverSummaryKeepsMessageTooLargeRecognisable(t *testing.T) {
	err := error(&FailoverSummaryError{Attempts: []FailoverAttempt{
		{Classification: FailoverClassification{Kind: "reason", Reason: FailoverServerError}, Err: errors.New("api 500")},
		{Classification: FailoverClassification{Kind: "reason", Reason: FailoverUnknown}, Err: ErrCLIMessageTooLarge},
	}})
	if !errors.Is(err, ErrCLIMessageTooLarge) {
		t.Fatal("errors.Is(summary, ErrCLIMessageTooLarge) must hold")
	}
	if errors.Is(&FailoverSummaryError{Attempts: []FailoverAttempt{
		{Classification: FailoverClassification{Kind: "reason"}, Err: errors.New("api 500")},
	}}, ErrCLIMessageTooLarge) {
		t.Fatal("an unrelated summary must not match")
	}
}
