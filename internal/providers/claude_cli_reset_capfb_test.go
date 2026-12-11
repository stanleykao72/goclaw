package providers

import (
	"os"
	"path/filepath"
	"testing"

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
