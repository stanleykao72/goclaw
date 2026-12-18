package agycli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	t.Setenv(configDirEnv, t.TempDir())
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

// agy ends between two turns: what is typed next must never reach a shell.
func TestSendPromptAfterAgyEnded(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, screenReply("q1", "done")+"\nsleep 2\nexit 0")
	record(sess, "q1", "done")
	if r := turn(t, sess, "q1"); r.Answer != "done" {
		t.Fatalf("answer=%q", r.Answer)
	}
	time.Sleep(3 * time.Second)
	ran := filepath.Join(t.TempDir(), "ran")
	_, err := sess.SendPrompt(context.Background(), "touch "+ran)
	time.Sleep(time.Second)
	if _, statErr := os.Stat(ran); statErr == nil {
		t.Error("the message was run as a shell command")
	}
	if !errors.Is(err, ErrNotSent) {
		t.Errorf("err=%v, want ErrNotSent", err)
	}
}

// agy ends while it works: the turn is over at once, not after TurnTimeout.
func TestSendPromptAgyEndsDuringTheTurn(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, "draw; echo 'esc to cancel'; sleep 1; exit 1")
	sess.opts.TurnTimeout = time.Minute
	start := time.Now()
	if r := turn(t, sess, "q1"); !r.TimedOut || r.Answer != "" {
		t.Errorf("timedOut=%v answer=%q", r.TimedOut, r.Answer)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("took %v", d)
	}
}

// Nothing is typed, and no Enter pressed, on a screen that does not take input.
func TestSendPromptOnlyTypesWhereAgyTakesInput(t *testing.T) {
	old := inputWait
	inputWait = 2 * time.Second
	t.Cleanup(func() { inputWait = old })
	// After the first turn agy shows something else; keys goes on to record what
	// is pressed there, ended by "q".
	open := func(t *testing.T, then string) (*Session, string) {
		t.Setenv(appDirEnv, t.TempDir())
		keys := filepath.Join(t.TempDir(), "keys")
		sess := fakeAgy(t, screenReply("q1", "done")+"\nsleep 2; draw; echo 'Something? for shortcuts'; printf '%s\\n' a b c d\n"+
			"stty raw; dd bs=1 count=1 of="+keys+" 2>/dev/null; stty -raw\n"+then, screenReply("q2", "second"))
		record(sess, "q1", "done")
		turn(t, sess, "q1")
		time.Sleep(3 * time.Second)
		return sess, keys
	}
	t.Run("Escape brings the input back", func(t *testing.T) {
		sess, keys := open(t, "draw; echo '? for shortcuts'")
		keepRecording(t, sess, "q2", "second")
		if r := turn(t, sess, "q2"); r.Answer != "second" {
			t.Errorf("answer=%q", r.Answer)
		}
		if got, _ := os.ReadFile(keys); string(got) != "\x1b" {
			t.Errorf("keys=%q", got)
		}
	})
	t.Run("it does not", func(t *testing.T) {
		sess, keys := open(t, "cat > /dev/null")
		if _, err := sess.SendPrompt(context.Background(), "q2"); !errors.Is(err, ErrNotSent) {
			t.Errorf("err=%v, want ErrNotSent", err)
		}
		if got, _ := os.ReadFile(keys); string(got) != "\x1b" {
			t.Errorf("keys=%q", got)
		}
	})
}

// agy ends right after its answer: the finished turn in the transcript counts.
func TestSendPromptAgyEndsAfterTheAnswer(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, screenReply("q1", "done")+"\nexit 0")
	record(sess, "q1", "finished answer")
	if r := turn(t, sess, "q1"); r.Answer != "finished answer" || r.TimedOut {
		t.Errorf("answer=%q timedOut=%v", r.Answer, r.TimedOut)
	}
}

func TestSendPromptOnAClosedSession(t *testing.T) {
	sess := fakeAgy(t)
	sess.Close()
	if _, err := sess.SendPrompt(context.Background(), "q1"); !errors.Is(err, ErrNotSent) {
		t.Errorf("err=%v, want ErrNotSent", err)
	}
}

// The startup question is answered at startup only: later Enter could approve a
// command that mentions trust.
func TestSendPromptNeverAcceptsTrustDuringATurn(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, "draw; printf 'Run this command?\\n  echo Do you trust me\\n> 1. Yes\\n  2. No\\n'; read answer; echo \"[$answer]\" > pressed")
	turn(t, sess, "q1")
	if _, err := os.Stat(filepath.Join(sess.opts.Workdir, "pressed")); err == nil {
		t.Error("Enter was pressed on a question")
	}
}

// A startup file may have opened a shell inside the shell, which then is still
// there when agy has ended, below what looks like agy's footer.
func TestSendPromptNeverTypesIntoAnOuterShell(t *testing.T) {
	if !tmuxAvailable() {
		t.Skip("tmux not available on PATH")
	}
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("no bash")
	}
	t.Setenv(appDirEnv, t.TempDir())
	dir := t.TempDir()
	bin := writeStub(t, dir, "agy.sh", "#!/bin/sh\nstty -echo\necho '? for shortcuts'\nread line\nprintf 'esc to cancel\\n'; sleep 1\n"+
		"printf '\\033[2J\\033[H\\033[3J> q1\\n  done\\n? for shortcuts\\n'\nsleep 3\nstty echo\n")
	name := uniqueSessionName()
	if err := newTmuxSession(name, 120, 40, dir); err != nil {
		t.Fatal(err)
	}
	sess := &Session{name: name, opts: applySessionDefaults(SessionOptions{Workdir: dir, TurnTimeout: 10 * time.Second})}
	t.Cleanup(func() { sess.Close() })
	tmuxSendKeys(name, "exec env PS1='$ ' /bin/bash --norc --noprofile", true)
	time.Sleep(time.Second)
	tmuxSendKeys(name, "env PS1='$ ' /bin/bash --norc --noprofile", true)
	time.Sleep(time.Second)
	tmuxSendKeys(name, buildInteractiveLaunch(bin, sess.opts), true)
	if err := sess.awaitReady(context.Background(), 15*time.Second); err != nil {
		t.Fatal(err)
	}
	sess.foreground = foregroundOf(name)
	record(sess, "q1", "done")
	if r := turn(t, sess, "q1"); r.Answer != "done" {
		t.Fatalf("answer=%q", r.Answer)
	}
	time.Sleep(4 * time.Second)
	if screen, _ := tmuxCapturePane(name, 0, false); !takesInput(screen) {
		t.Fatalf("the shell is to show agy's old footer:\n%s", screen)
	}
	_, err := sess.SendPrompt(context.Background(), "touch ran")
	time.Sleep(time.Second)
	if _, statErr := os.Stat(filepath.Join(dir, "ran")); statErr == nil {
		t.Error("the message was run as a shell command")
	}
	if !errors.Is(err, ErrNotSent) {
		t.Errorf("err=%v, want ErrNotSent", err)
	}
}

// The layout of agy 1.6.0, idle and at work.
func TestTakesInput(t *testing.T) {
	rule := strings.Repeat("─", 200)
	footer := func(left string) string {
		return left + strings.Repeat(" ", 150) + "auto · Orchestrator · Gemini 4 Neon · high"
	}
	screen := func(lines ...string) string {
		return strings.Join(append([]string{"> 今天星期幾", "", "▸ Thought for 2s", "", "  星期三。", ""}, lines...), "\n") + "\n\n\n"
	}
	for name, tc := range map[string]struct {
		screen string
		want   bool
	}{
		"idle":                   {screen(rule, ">", rule, footer("? for shortcuts")), true},
		"idle with a hint":       {screen(rule, "> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)", rule, footer("? for shortcuts")), true},
		"two lines below":        {screen(rule, ">", rule, footer("? for shortcuts"), "update available", "run agy update"), true},
		"at work":                {screen("⣯  Generating...", rule, ">", rule, footer("esc to cancel")), false},
		"footer only quoted":     {screen("  ? for shortcuts", "Run this command?", "> 1. Yes", "  2. No"), false},
		"idle, work quoted high": {screen("  esc to cancel", rule, ">", rule, footer("? for shortcuts")), true},
		"empty":                  {"", false},
	} {
		if got := takesInput(tc.screen); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// What is logged of a screen shows its layout and none of its words.
func TestScreenShape(t *testing.T) {
	got := screenShape("gone\n秘密 token-123\n\n────────\n> /home/someone\n────────\n? for shortcuts   high\n", 5)
	if got != "a a-0 | ─ | > /a/a | ─ | ? a a a" {
		t.Errorf("shape=%q", got)
	}
}

func TestAsMessage(t *testing.T) {
	for in, want := range map[string]string{
		"hello": "hello", "你好 /clear": "你好 /clear", "": "", "3 件": "3 件",
		"/clear": "Message: /clear", "  /clear": "Message: /clear", "!ls": "Message: !ls", "?": "Message: ?",
		"！ls": "Message: ！ls", "／clear": "Message: ／clear", "\u3000!ls": "Message: !ls", "\u200b!ls": "Message: \u200b!ls",
		"\n!ls":                     "Message: !ls",
		"\x1b!ls":                   "Message: !ls",
		"看\r!ls":                    "看 !ls",
		"看\n!ls\n/clear":            "看\n> !ls\n> /clear",
		"看\n  !ls\n\n\u200b/clear":  "看\n>   !ls\n\n> \u200b/clear",
		"看\r\n！ls\n／x\n＠y\n@z":      "看\n> ！ls\n> ／x\n> ＠y\n> @ z",
		"!a\n!b":                    "Message: !a\n> !b",
		"看\n- a!\n  b/c\n":          "看\n- a!\n  b/c\n",
		"@/etc/passwd":              "Message: @ /etc/passwd",
		"看 @notes.md":               "看 @ notes.md",
		"（@a.txt）":                  "Message: （@ a.txt）",
		"mail a.b@example.com":      "mail a.b@example.com",
		"請寄到a.b@example.com。謝謝":     "請寄到a.b@example.com。謝謝",
		"Mail <a.b@example.com>, x": "Mail <a.b@example.com>, x",
		"Mail a.b@example.com.":     "Mail a.b@example.com.",
		"請看@notes.md":               "請看@ notes.md",
		"看@/etc/passwd":             "看@ /etc/passwd",
		"請讀@../x":                   "請讀@ ../x",
		"讀@~/x":                     "讀@ ~/x",
		"x1@/etc/passwd":            "x1@ /etc/passwd",
		"x@../y":                    "x@ ../y",
		"x@etc/passwd":              "x@ etc/passwd",
		"x@etc.d/passwd":            "x@ etc.d/passwd",
		"a@example.com@/etc/x":      "a@ example.com@ /etc/x",
		"a@example.com,@/etc/x":     "a@ example.com,@ /etc/x",
		"@@/etc/x":                  "Message: @ @ /etc/x",
		"5 @ 3":                     "5 @ 3",
		"a\x03b\x1b[201~c\r\nd\te":  "ab[201~c\nd e",
	} {
		if got := asMessage(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

// Through the session: agy's input line gets the plain message, and the answer
// to it is found.
func TestSendPromptTypesAPlainMessage(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, "printf '%s' \"$line\" > typed; "+screenReply("q1", "done"))
	record(sess, "Message: !touch x", "好")
	if r := turn(t, sess, "!touch x"); r.Answer != "好" {
		t.Errorf("answer=%q", r.Answer)
	}
	if typed, _ := os.ReadFile(filepath.Join(sess.opts.Workdir, "typed")); string(typed) != "Message: !touch x" {
		t.Errorf("typed=%q", typed)
	}
}

// Lines further down that begin with ! or / stay inside one paste, so none is
// the start of an input line; a message cannot end the paste itself.
func TestSendPromptPastesLinesAsOneMessage(t *testing.T) {
	if !tmuxAvailable() {
		t.Skip("tmux not available on PATH")
	}
	t.Setenv(appDirEnv, t.TempDir())
	want := "\x1b[200~first\r> !touch x\r> /clear [201~\r> !y\x1b[201~\r"
	dir := t.TempDir()
	bin := writeStub(t, t.TempDir(), "agy.sh", fmt.Sprintf("#!/bin/sh\nstty raw -echo\nprintf '\\033[?2004h? for shortcuts\\r\\n'\n"+
		"dd bs=1 count=%d of=typed 2>/dev/null\nsleep 60\n", len(want)))
	sess, err := NewSession(context.Background(), bin, SessionOptions{Workdir: dir, ReadyTimeout: 15 * time.Second, TurnTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	turn(t, sess, "first\n!touch x\r\n/clear \x1b[201~\n!y")
	if typed, _ := os.ReadFile(filepath.Join(dir, "typed")); string(typed) != want {
		t.Errorf("typed=%q want %q", typed, want)
	}
}

// Should agy not have asked for bracketed paste, each line is submitted by itself:
// none may then be a command. This agy runs lines that begin with !.
func TestSendPromptLinesAreNoCommandsWithoutBracketedPaste(t *testing.T) {
	if !tmuxAvailable() {
		t.Skip("tmux not available on PATH")
	}
	t.Setenv(appDirEnv, t.TempDir())
	dir := t.TempDir()
	bin := writeStub(t, t.TempDir(), "agy.sh", "#!/bin/sh\nstty -echo\necho '? for shortcuts'\n"+
		"while read -r line; do printf '%s\\n' \"$line\" >> typed; case \"$line\" in '!'*) sh -c \"${line#!}\";; esac; done\n")
	sess, err := NewSession(context.Background(), bin, SessionOptions{Workdir: dir, ReadyTimeout: 15 * time.Second, TurnTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	turn(t, sess, "first\n!touch ran\n  !touch ran\nlast")
	if typed, _ := os.ReadFile(filepath.Join(dir, "typed")); string(typed) != "first\n> !touch ran\n>   !touch ran\nlast\n" {
		t.Errorf("typed=%q", typed)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Error("a line of the message was run as a command")
	}
}

// Enter may have arrived although tmux reports an error: the message is then not
// one that is safe to send again. Typing the text alone does nothing.
func TestSendPromptFailureOfEnterIsNotUnsent(t *testing.T) {
	for _, tc := range []struct {
		failing string
		unsent  bool
	}{{"Enter", false}, {"--", true}} {
		sess := fakeAgy(t)
		real, err := tmuxPath()
		if err != nil {
			t.Fatal(err)
		}
		wrapper := writeStub(t, t.TempDir(), "tmux", "#!/bin/sh\nfor a; do [ \"$a\" = "+tc.failing+" ] && exit 1; done\nexec "+shellSingleQuote(real)+" \"$@\"\n")
		old := lookupTmux
		lookupTmux = func() (string, error) { return wrapper, nil }
		resetTmuxPathCache()
		_, err = sess.SendPrompt(context.Background(), "q1")
		lookupTmux = old
		resetTmuxPathCache()
		if err == nil || errors.Is(err, ErrNotSent) != tc.unsent {
			t.Errorf("%s fails: err=%v, want unsent=%v", tc.failing, err, tc.unsent)
		}
	}
}

// agy ends in the middle of its work: what it had said so far is not an answer.
func TestSendPromptAgyEndsInTheMiddleOfATurn(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, "draw; echo 'esc to cancel'; sleep 1; exit 0")
	now := time.Now().Add(2 * time.Second)
	call := stamped(now, "我先查一下")
	call["tool_calls"] = []string{"run_command"}
	writeTranscript("c1", userInput(now, "q1"), call)
	writeHistory(map[string]string{"workspace": sess.opts.Workdir, "conversationId": "c1"})
	if r := turn(t, sess, "q1"); r.Answer != "" || !r.TimedOut {
		t.Errorf("answer=%q timedOut=%v", r.Answer, r.TimedOut)
	}
}

// A startup screen nobody knows: the message was not sent. Not so when the
// caller gave up.
func TestNewSessionNotReady(t *testing.T) {
	if !tmuxAvailable() {
		t.Skip("tmux not available on PATH")
	}
	bin := writeStub(t, t.TempDir(), "agy.sh", "#!/bin/sh\necho 'Something new'\nsleep 60\n")
	_, err := NewSession(context.Background(), bin, SessionOptions{Workdir: t.TempDir(), ReadyTimeout: time.Second})
	if !errors.Is(err, ErrNotSent) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err=%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err = NewSession(ctx, bin, SessionOptions{Workdir: t.TempDir()}); err == nil || errors.Is(err, ErrNotSent) {
		t.Errorf("given up by the caller: err=%v", err)
	}
}
