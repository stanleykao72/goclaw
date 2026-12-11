package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ResetCLISession must also clear the monthly cap-fallback sessions
// (":capfb-YYYY-MM") of the same key, or /reset, sessions.reset and stateless
// cron would resume a CLI session that still holds the pre-reset conversation.
func TestResetCLISessionAlsoClearsCapFallbackSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	base := t.TempDir()

	seed := func(sessionKey string) (claudeMD, jsonl string) {
		dir := filepath.Join(base, sanitizePathSegment(sessionKey))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		claudeMD = filepath.Join(dir, "CLAUDE.md")
		if err := os.WriteFile(claudeMD, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		resolved, _ := filepath.EvalSymlinks(dir)
		proj := filepath.Join(home, ".claude", "projects", claudeProjectPathEncoder.ReplaceAllString(resolved, "-"))
		if err := os.MkdirAll(proj, 0o755); err != nil {
			t.Fatal(err)
		}
		jsonl = filepath.Join(proj, deriveSessionUUID(sessionKey).String()+".jsonl")
		if err := os.WriteFile(jsonl, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	const key = "agent:a:lw:group:C1"
	var gone []string
	for _, k := range []string{key, key + ":capfb-2026-11", key + ":capfb-2026-12"} {
		md, js := seed(k)
		gone = append(gone, md, js)
	}
	// Another conversation's cap-fallback session, and a key that merely shares the prefix.
	otherMD, otherJS := seed("agent:a:lw:group:C2:capfb-2026-12")
	prefixMD, prefixJS := seed(key + "2:capfb-2026-12")

	ResetCLISession(base, key)

	for _, p := range gone {
		if exists(p) {
			t.Errorf("not cleared by reset: %s", p)
		}
	}
	for _, p := range []string{otherMD, otherJS, prefixMD, prefixJS} {
		if !exists(p) {
			t.Errorf("reset of %q removed an unrelated session file: %s", key, p)
		}
	}
	_ = uuid.Nil
}

// G12: the cold-session preamble names the tools of earlier assistant tool
// calls (so the CLI knows WHAT ran) and replays their results, but never their
// arguments (they can be large and carry credential-like fields).
func TestColdSeedPreambleNamesToolsWithoutArguments(t *testing.T) {
	got := buildColdSeedPreamble([]Message{
		{Role: "user", Content: "log 2h on X"},
		{Role: "assistant", ToolCalls: []ToolCall{
			{ID: "t1", Name: "mcp_odoo_create_timesheet", Arguments: map[string]any{"api_key": "S3CR3T-ARG"}},
			{ID: "t2", Name: "mcp_odoo_search"},
		}},
		{Role: "tool", ToolCallID: "t1", Content: "TIMESHEET-CREATED-4711"},
	})
	for _, want := range []string{"mcp_odoo_create_timesheet", "mcp_odoo_search", "TIMESHEET-CREATED-4711"} {
		if !strings.Contains(got, want) {
			t.Fatalf("preamble lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "S3CR3T-ARG") || strings.Contains(got, "api_key") {
		t.Fatalf("preamble leaks tool call arguments:\n%s", got)
	}
}

// G14: clearing a cap-fallback session must take the same per-session lock the
// CLI calls take. A call still running on that cliKey rewrites the .jsonl when it
// ends, which would turn the just-cleared session warm again.
func TestResetCapFallbackSessionWaitsForSessionLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	base := t.TempDir()
	p := &ClaudeCLIProvider{baseWorkDir: base}

	const key, suffix = "agent:a:lw:group:C1", ":capfb-2026-12"
	cliKey := key + suffix
	dir := filepath.Join(base, sanitizePathSegment(cliKey))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeMD := filepath.Join(dir, "CLAUDE.md")
	if err := os.WriteFile(claudeMD, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	exists := func() bool { _, err := os.Stat(claudeMD); return err == nil }

	unlock := p.lockSession(cliKey) // a CLI call is "running" on this cliKey
	done := make(chan error, 1)
	go func() { done <- p.ResetCapFallbackSession(key, suffix) }()

	select {
	case <-done:
		t.Fatal("ResetCapFallbackSession returned while the session lock was held")
	case <-time.After(300 * time.Millisecond):
	}
	if !exists() {
		t.Fatal("session files were deleted while the session lock was held")
	}

	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reset: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ResetCapFallbackSession did not finish after the lock was released")
	}
	if exists() {
		t.Fatal("session files not deleted after the lock was released")
	}
}

// G15: the cold preamble travels through argv (claude-cli, grok-cli "-p"),
// where one string is capped at 128 KiB on Linux. It is therefore
// bounded: 60,000 characters in total, 4,000 per tool result.
func preambleChars(s string) int { return len([]rune(s)) }

func TestColdSeedPreambleToolResultLimit(t *testing.T) {
	build := func(n int) string {
		return buildColdSeedPreamble([]Message{
			{Role: "user", Content: "go"},
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "t1", Name: "big_tool"}}},
			{Role: "tool", ToolCallID: "t1", Content: strings.Repeat("x", n)},
		})
	}
	at := build(4000)
	if !strings.Contains(at, strings.Repeat("x", 4000)) || strings.Contains(at, "…[truncated]") {
		t.Fatalf("a 4000-char tool result must be kept whole and unmarked")
	}
	over := build(4001)
	if strings.Contains(over, strings.Repeat("x", 4001)) || !strings.Contains(over, "…[truncated]") {
		t.Fatalf("a 4001-char tool result must be cut and marked")
	}
	if !strings.Contains(over, "[called tools: big_tool]") {
		t.Fatalf("the tool-name line must survive truncation")
	}
	huge := build(1 << 20)
	if n := preambleChars(huge); n > 60000 {
		t.Fatalf("preamble with a 1 MiB tool result is %d chars, want <= 60000", n)
	}
}

func TestColdSeedPreambleTotalLimitDropsOldestFirst(t *testing.T) {
	build := func(filler int) string {
		return buildColdSeedPreamble([]Message{
			{Role: "user", Content: "OLDEST-TURN"},
			{Role: "user", Content: "NEWEST-" + strings.Repeat("a", filler)},
		})
	}
	// The preamble grows by exactly one char per filler char while it is under the limit.
	fixed := preambleChars(build(1)) - 1
	exact := build(60000 - fixed)
	if n := preambleChars(exact); n != 60000 {
		t.Fatalf("test setup: preamble is %d chars, want exactly 60000", n)
	}
	if !strings.Contains(exact, "OLDEST-TURN") || strings.Contains(exact, "[older turns omitted]") {
		t.Fatalf("a preamble of exactly 60000 chars must be kept whole")
	}
	over := build(60000 - fixed + 1)
	if strings.Contains(over, "OLDEST-TURN") || !strings.Contains(over, "[older turns omitted]") {
		t.Fatalf("a 60001-char preamble must drop the oldest turn and say so")
	}
	if !strings.Contains(over, "NEWEST-") {
		t.Fatalf("the newest turn must be kept")
	}
	if n := preambleChars(over); n > 60000 {
		t.Fatalf("preamble is %d chars, want <= 60000", n)
	}
}

func TestColdSeedPreambleManyTurnsKeepsNewest(t *testing.T) {
	var turns []Message
	for i := 0; i < 200; i++ {
		turns = append(turns, Message{Role: "user", Content: "turn-" + strings.Repeat("z", 1000) + "-end-" + string(rune('A'+i%26)) + "-" + itoa3(i)})
	}
	got := buildColdSeedPreamble(turns)
	if n := preambleChars(got); n > 60000 {
		t.Fatalf("preamble is %d chars, want <= 60000", n)
	}
	if !strings.Contains(got, "-"+itoa3(199)) || strings.Contains(got, "-end-A-"+itoa3(0)) || !strings.Contains(got, "[older turns omitted]") {
		t.Fatalf("want newest turn kept, oldest dropped, omission marked")
	}
}

func itoa3(i int) string {
	return string([]byte{byte('0' + i/100), byte('0' + i/10%10), byte('0' + i%10)})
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
