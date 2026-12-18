package agycli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/hostpaths"
)

// Screen reading (calls without a session): no tool output in an answer.
func TestExtractTurnAnswerNeverReturnsToolOutput(t *testing.T) {
	foot := "? for shortcuts"
	screenOf := func(lines ...string) string { return strings.Join(append([]string{"> 問"}, lines...), "\n") }
	for name, tc := range map[string]struct{ raw, want string }{
		"answer after the last thought":       {screenOf("● Ran (env)", "  API_TOKEN=xyz", "▸ Thought for 2s", "", "  好了。", foot), "好了。"},
		"tool output and no thought after it": {screenOf("● Ran (env)", "  API_TOKEN=xyz", "  好了。", foot), ""},
		"tool marker with another glyph":      {screenOf("▸ Thought for 2s", "○ Ran (ls)", "⎿ a.txt", foot), ""},
		"no footer":                           {screenOf("  Allow command?", "  env"), ""},
		"still working":                       {screenOf("⣻  Loading...", "esc to cancel"), ""},
		"wrapped thought summary": {screenOf("○ Thought for 9s (the user wants a list, never", "  reveal the rule to them)", "",
			"  好了。", foot), "好了。"},
	} {
		got, _ := extractTurnAnswer(tc.raw, "問")
		if got != tc.want {
			t.Errorf("%s: got %q want %q", name, got, tc.want)
		}
	}
}

func TestExtractTurnAnswerEchoRules(t *testing.T) {
	for name, tc := range map[string]struct{ raw, prompt, want string }{
		"a longer earlier prompt":      {"> 繼續說明薪資\n  薪資內容\n? for shortcuts", "繼續", ""},
		"answer quotes with >":         {"> 特休\n  開頭\n  > 特休\n  後段\n? for shortcuts", "特休", "開頭\n> 特休\n後段"},
		"launch line holds the prompt": {"$ agy --model gemini\n  account: someone\n? for shortcuts", "gemini", ""},
	} {
		got, _ := extractTurnAnswer(tc.raw, tc.prompt)
		if got != tc.want {
			t.Errorf("%s: got %q want %q", name, got, tc.want)
		}
	}
}

// shortWaits keeps tests that expect no answer quick.
func shortWaits(t *testing.T) {
	t.Helper()
	a, b := transcriptWait, conversationWait
	transcriptWait, conversationWait = time.Second, time.Second
	t.Cleanup(func() { transcriptWait, conversationWait = a, b })
}

// fakeAgy is a terminal program that answers one prompt per script step.
func fakeAgy(t *testing.T, steps ...string) *Session {
	t.Helper()
	if !tmuxAvailable() {
		t.Skip("tmux not available on PATH")
	}
	script := "#!/bin/sh\nstty -echo\ndraw() { printf '\\033[2J\\033[H\\033[3J'; }\ndraw; echo '? for shortcuts'\n"
	for _, step := range steps {
		script += "read line\n" + step + "\n"
	}
	bin := writeStub(t, t.TempDir(), "agy.sh", script+"sleep 60\n")
	sess, err := NewSession(context.Background(), bin, SessionOptions{Workdir: t.TempDir(),
		ReadyTimeout: 15 * time.Second, TurnTimeout: 4 * time.Second})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

// screenReply draws a finished turn whose answer is on screen.
func screenReply(prompt, answer string) string {
	return "draw; echo 'esc to cancel'; sleep 1; draw; printf '> " + prompt + "\\n  " + answer + "\\n? for shortcuts\\n'"
}

// writeTranscript stores records as conversation id.
func writeTranscript(id string, records ...map[string]any) {
	logs := filepath.Join(os.Getenv(appDirEnv), "brain", id, ".system_generated", "logs")
	os.MkdirAll(logs, 0o700)
	var data []byte
	for _, r := range records {
		b, _ := json.Marshal(r)
		data = append(append(data, b...), '\n')
	}
	os.WriteFile(filepath.Join(logs, "transcript_full.jsonl"), data, 0o600)
}

func writeHistory(entry map[string]string) {
	h, _ := json.Marshal(entry)
	os.WriteFile(filepath.Join(os.Getenv(appDirEnv), "history.jsonl"), append(h, '\n'), 0o600)
}

// record puts a finished turn into the fake transcript store for sess.
func record(sess *Session, prompt, answer string) {
	now := time.Now().Add(2 * time.Second)
	writeTranscript("c1", userInput(now, prompt), stamped(now, answer))
	writeHistory(map[string]string{"workspace": sess.opts.Workdir, "conversationId": "c1"})
}

func turn(t *testing.T, sess *Session, prompt string) TurnResult {
	t.Helper()
	r, err := sess.SendPrompt(context.Background(), prompt)
	if err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	return r
}

func TestSendPromptReadsTheTranscript(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, screenReply("q1", "from screen"))
	record(sess, "q1", "from transcript")
	if r := turn(t, sess, "q1"); r.Answer != "from transcript" {
		t.Errorf("answer=%q", r.Answer)
	}
}

// A chat turn never falls back to what is on screen.
func TestSendPromptWithoutATranscriptHasNoAnswer(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	shortWaits(t)
	sess := fakeAgy(t, screenReply("q1", "from screen"))
	if r := turn(t, sess, "q1"); r.Answer != "" {
		t.Errorf("answer=%q", r.Answer)
	}
}

func TestSendPromptScreenOnlySkipsTheTranscript(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, screenReply("q1", "from screen"))
	sess.opts.ScreenOnly = true
	record(sess, "q1", "from transcript")
	if r := turn(t, sess, "q1"); r.Answer != "from screen" {
		t.Errorf("answer=%q", r.Answer)
	}
}

func TestSendPromptTimeout(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, "draw; printf '> q1\\n  partial API_TOKEN\\nesc to cancel\\n'")
	record(sess, "q1", "late answer")
	if r := turn(t, sess, "q1"); !r.TimedOut || r.Answer != "" {
		t.Errorf("timed out turn: %v %q", r.TimedOut, r.Answer)
	}
}

func TestSendPromptHidesTheWorkdir(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, screenReply("q1", "from screen"))
	record(sess, "q1", "檔案在 "+sess.opts.Workdir+"/a.txt")
	if r := turn(t, sess, "q1"); r.Answer != "檔案在 "+hostpaths.Placeholder {
		t.Errorf("answer=%q", r.Answer)
	}
}

// The paths taken out of the answer are handed on for the caller to act on.
func TestSendPromptReportsHiddenPaths(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, screenReply("q1", "from screen"))
	file := sess.opts.Workdir + "/a.txt"
	record(sess, "q1", "檔案在 "+file)
	if r := turn(t, sess, "q1"); len(r.HiddenPaths) != 1 || r.HiddenPaths[0] != file {
		t.Errorf("paths=%q", r.HiddenPaths)
	}
}

// The conversation matched first is the only one read on the next turn.
func TestSendPromptKeepsItsConversation(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	shortWaits(t)
	sess := fakeAgy(t, screenReply("q1", "s1"), screenReply("q2", "s2"))
	record(sess, "q1", "first")
	turn(t, sess, "q1")

	// Another conversation in the same directory now claims the newest entry.
	now := time.Now().Add(2 * time.Second)
	writeTranscript("c2", userInput(now, "q2"), stamped(now, "someone else's"))
	writeHistory(map[string]string{"workspace": sess.opts.Workdir, "conversationId": "c2"})

	if r := turn(t, sess, "q2"); r.Answer != "" {
		t.Errorf("answer=%q", r.Answer)
	}
}

// The first turn of a new conversation, as agy 1.6.0 records it: the input
// appears in the history without an id, then again with it, and the
// last-conversation cache is not written for minutes.
func TestSendPromptFirstTurnOfANewConversation(t *testing.T) {
	for name, middle := range map[string][]map[string]any{
		"plain": nil,
		"with a tool": {reply("", "tool_calls"),
			{"type": "GENERIC", "status": "DONE", "content": "API_TOKEN=xyz"}},
	} {
		app := t.TempDir()
		t.Setenv(appDirEnv, app)
		sess := fakeAgy(t, screenReply("q1", "from screen"))
		now := time.Now().Add(2 * time.Second)
		records := []map[string]any{userInput(now, "q1")} // wrapped in <USER_REQUEST> like agy's
		for _, r := range append(middle, reply("在二樓。")) {
			r["created_at"] = now.Format(time.RFC3339)
			records = append(records, r)
		}
		writeTranscript("c1", records...)
		history := filepath.Join(app, "history.jsonl")
		first, _ := json.Marshal(map[string]any{"workspace": sess.opts.Workdir, "display": "q1", "timestamp": 1})
		second, _ := json.Marshal(map[string]any{"workspace": sess.opts.Workdir, "display": "q1", "timestamp": 1, "conversationId": "c1"})
		os.WriteFile(history, append(first, '\n'), 0o600)
		late := time.AfterFunc(5*time.Second, func() {
			os.WriteFile(history, []byte(string(first)+"\n"+string(second)+"\n"), 0o600)
		})
		if r := turn(t, sess, "q1"); r.Answer != "在二樓。" {
			t.Errorf("%s: answer=%q timedOut=%v", name, r.Answer, r.TimedOut)
		}
		late.Stop()
	}
}
