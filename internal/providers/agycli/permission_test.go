package agycli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// commandPrompt follows agy 1.6.0's wording. Only the header, the question and
// options 1 and 4 are known from a real screen; the rest is filled in.
const commandPrompt = `● Read(mcp/goclaw-bridge/list_files.json)
● Read(mcp/goclaw-bridge/message.json)

Requesting permission for: ls -la; find . -maxdepth 3 -name "report.xlsx"

Run this command?
> 1. Yes
  2. Yes, and always allow 'ls' in this conversation
  3. Yes, and always allow 'ls' (Persist to settings.json)
  4. No, cancel

  esc to cancel`

// bridgePrompt is agy 1.6.0 asking about a tool of the bridge.
const bridgePrompt = `MCP
goclaw-bridge/list_files

Allow calling this tool?
> 1. Yes, allow tool call
  2. Yes, and always allow tool 'goclaw-bridge/list_files' in this conversation
  3. Yes, and always allow tool 'goclaw-bridge/list_files' (Persist to settings.json)
  4. No, deny tool call
  5. No, and always deny for goclaw-bridge/list_files in this conversation
  6. No, and always deny for goclaw-bridge/list_files (Persist to settings.json)`

func TestRefusalKey(t *testing.T) {
	boxed := "│ Requesting permission for: ls │\n│ Run this command? │\n│ ❯ 1. Yes │\n│   2. No │"
	for name, tc := range map[string]struct {
		screen string
		shown  bool
		key    string
	}{
		"command":             {commandPrompt, true, "4"},
		"fewer options":       {"Allow access to this file?\n> 1. Yes, allow access\n  2. No, cancel\n", true, "2"},
		"tool":                {"Allow calling this tool?\n> 1. Yes\n  2. Yes, and always allow tool 'x' (Persist to y)\n  3. No\n", true, "3"},
		"bridge tool":         {bridgePrompt, true, "4"},
		"two plain refusals":  {"Run this command?\n> 1. Yes\n  2. No\n  3. No, cancel\n", true, ""},
		"boxed":               {boxed, true, "2"},
		"never a saved rule":  {"Run this command?\n> 1. Yes\n  2. No, and always deny for ls (Persist to y)\n", true, ""},
		"never a text entry":  {"Run this command?\n> 1. Yes\n  2. No, and tell agy what to do differently\n", true, ""},
		"ready":               {strings.Replace(commandPrompt, busyMarker, readyMarker, 1), false, ""},
		"both markers":        {commandPrompt + "\n" + readyMarker, true, "4"},
		"numbered answer":     {"  要先做哪個？\n  1. Yes 的意思\n  2. No 的意思\n  esc to cancel", false, ""},
		"choice menu":         {"Which city?\n  1. Taipei\n  2. Tokyo\n  ↑/↓ Navigate · enter Select · esc Skip", false, ""},
		"scrolled past":       {commandPrompt + "\n" + strings.Repeat("● 其他工作\n", 10), false, ""},
		"busy":                {"⣻  Loading...\nesc to cancel", false, ""},
		"numbers repeat":      {"Allow calling this tool?\n> 1. Yes\n  2. Yes, and always allow\n  2. No\n  3. No, and tell agy why\n", true, ""},
		"numbers skip":        {"Allow calling this tool?\n> 1. Yes\n  3. No\n", true, ""},
		"saved rule named No": {"Run this command?\n> 1. Yes\n  2. No, cancel and always deny\n", true, ""},
		"later option list":   {"1. Yes\n" + commandPrompt, true, "4"},
		"typed after it":      {"Allow it to ship?\n1. Yes\n2. No\n> 1\n⣻ Loading...\nesc to cancel", false, ""},
		"footer quoted above": {"> what does ? for shortcuts mean\n" + commandPrompt, true, "4"},
	} {
		p, shown := findPermissionPrompt(tc.screen)
		if shown != tc.shown || p.refusal != tc.key {
			t.Errorf("%s: shown=%v key=%q, want %v %q", name, shown, p.refusal, tc.shown, tc.key)
		}
	}
}

// ask draws the prompt, reads one key as agy does and notes it in ./keys.
func ask(command string) string {
	return "draw; cat <<'EOF'\n" + strings.Replace(commandPrompt, "ls -la;", command, 1) + "\nEOF\n" +
		"stty -icanon min 1; dd bs=1 count=1 2>/dev/null >> keys; stty icanon\n"
}

func keys(sess *Session) string {
	b, _ := os.ReadFile(filepath.Join(sess.opts.Workdir, "keys"))
	return string(b)
}

// keepRecording is record for a message that is sent only after a while.
func keepRecording(t *testing.T, sess *Session, prompt, answer string) {
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			record(sess, prompt, answer)
			select {
			case <-done:
				return
			case <-time.After(time.Second):
			}
		}
	}()
}

func turnTimeout(sess *Session, d time.Duration) { sess.opts.TurnTimeout = d }

// The reported case: the prompt is refused at once and agy goes on to answer.
func TestSendPromptRefusesPermissionAndContinues(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, ask("ls;")+screenReply("q1", "done"))
	turnTimeout(sess, 30*time.Second)
	record(sess, "q1", "已傳送")
	start := time.Now()
	r := turn(t, sess, "q1")
	if r.Answer != "已傳送" || r.TimedOut || r.Blocked {
		t.Errorf("answer=%q timedOut=%v blocked=%v", r.Answer, r.TimedOut, r.Blocked)
	}
	if keys(sess) != "4" {
		t.Errorf("keys=%q, want only the refusal", keys(sess))
	}
	if took := time.Since(start); took > 12*time.Second {
		t.Errorf("took %v", took)
	}
}

// The screen of a prompt may mention trust; that must never be answered with
// Enter, which picks "Yes".
func TestSendPromptNeverPressesEnterOnAPrompt(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	step := strings.Replace(ask("cat trust.txt;"), "\n  esc to cancel", "", 1)
	// Nothing highlighted, so not surely a prompt, and worded like the startup question.
	odd := strings.Replace(step, "> 1. Yes\n", "1. Yes, I trust the contents\n", 1)
	sess := fakeAgy(t, step+odd+screenReply("q1", "done"))
	turnTimeout(sess, 30*time.Second)
	record(sess, "q1", "好")
	if r := turn(t, sess, "q1"); r.Answer != "好" || keys(sess) != "4\x1b" {
		t.Errorf("answer=%q keys=%q", r.Answer, keys(sess))
	}
}

// screens that wait for a key but do not look like agy's prompts. The footer of
// an idle agy is quoted on them.
var oddPrompts = map[string]string{
	"no numbers": "> what is ? for shortcuts\n\nAllow this?\n> Yes\n  No\n\n  ↑/↓ Navigate · enter Select",
	"no footer":  "> what is ? for shortcuts\n\nGo ahead with it\n> Yes\n  No\n  Maybe\n  Later",
}

func draws(screen string) string {
	return "draw; cat <<'EOF'\n" + screen + "\nEOF\nstty -icanon min 1; dd bs=1 count=1 2>/dev/null >> keys; stty icanon\n"
}

// What cannot be read is dismissed with Escape, in a turn and between two.
func TestSendPromptDismissesAnUnreadableScreen(t *testing.T) {
	for name, screen := range oddPrompts {
		t.Run(name, func(t *testing.T) {
			t.Setenv(appDirEnv, t.TempDir())
			sess := fakeAgy(t, draws(screen)+screenReply("q1", "done")+"\nsleep 2\n"+draws(screen)+"draw; echo '? for shortcuts'",
				screenReply("q2", "done"))
			turnTimeout(sess, 30*time.Second)
			record(sess, "q1", "一")
			if r := turn(t, sess, "q1"); r.Answer != "一" || keys(sess) != "\x1b" {
				t.Errorf("answer=%q keys=%q", r.Answer, keys(sess))
			}
			time.Sleep(3 * time.Second)
			keepRecording(t, sess, "q2", "二")
			if r := turn(t, sess, "q2"); r.Answer != "二" || keys(sess) != "\x1b\x1b" {
				t.Errorf("second: answer=%q keys=%q", r.Answer, keys(sess))
			}
		})
	}
}

// An answer or a message that reads like a prompt gets no key while agy works.
func TestSendPromptLeavesAlikeTextAlone(t *testing.T) {
	quote := "Requesting permission for: ls\nRun this command?\n> 1. Yes\n  2. No\nwhat is this"
	for name, tc := range map[string]struct{ message, screen string }{
		"earlier answer":   {"1", "Allow the supplier to ship early?\n1. Yes\n2. No\n\n> 1\n"},
		"answer so far":    {"q1", "> q1\nAllow the supplier to ship early?\n1. Yes\n2. No\n"},
		"quoted in prompt": {quote, "> Requesting permission for: ls\n  Run this command?\n  > 1. Yes\n    2. No\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(appDirEnv, t.TempDir())
			lines := strings.Count(tc.message, "\n")
			working := strings.Repeat("read line\n", lines) +
				"for i in 1 2 3 4 5 6 7 8; do draw; cat <<'EOF'\n" + tc.screen + "EOF\necho \"working $i\"; echo 'esc to cancel'; sleep 1; done\n" +
				"stty -icanon min 0 time 1; dd bs=1 count=9 2>/dev/null >> keys; stty icanon\n"
			sess := fakeAgy(t, working+screenReply("q1", "done"))
			turnTimeout(sess, 40*time.Second)
			record(sess, tc.message, "好")
			if r := turn(t, sess, tc.message); r.Answer != "好" || r.Blocked || keys(sess) != "" {
				t.Errorf("answer=%q blocked=%v keys=%q", r.Answer, r.Blocked, keys(sess))
			}
		})
	}
}

// A message that quotes a prompt does not switch the refusal off.
func TestSendPromptRefusesThePromptTheMessageQuotes(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	message := "why: Requesting permission for: ls Run this command?"
	sess := fakeAgy(t, ask("ls;")+screenReply("q1", "done"))
	turnTimeout(sess, 40*time.Second)
	record(sess, message, "好")
	if r := turn(t, sess, message); r.Answer != "好" || keys(sess) != "\x1b" {
		t.Errorf("answer=%q keys=%q", r.Answer, keys(sess))
	}
}

// A prompt that comes up after agy looked finished, while the answer is awaited.
func TestSendPromptRefusesAPromptWhileWaitingForTheAnswer(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, "draw; echo 'esc to cancel'; sleep 1; draw; echo '? for shortcuts'; sleep 2\n"+ask("ls;")+screenReply("q1", "done")+"\ntouch finished")
	turnTimeout(sess, 40*time.Second)
	finished := filepath.Join(sess.opts.Workdir, "finished")
	go func() {
		for i := 0; i < 300; i++ {
			if _, err := os.Stat(finished); err == nil {
				record(sess, "q1", "好")
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	if r := turn(t, sess, "q1"); r.Answer != "好" || keys(sess) != "4" {
		t.Errorf("answer=%q keys=%q", r.Answer, keys(sess))
	}
}

// When refusing ends agy's turn without an answer, it is told once to go on
// another way. Words that came with the refused call are not an answer.
func TestSendPromptAsksAgyToContinueAfterARefusal(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, ask("ls;")+screenReply("q1", "cancelled"),
		"printf '%s' \"$line\" > second; "+screenReply("again", "done"))
	turnTimeout(sess, 40*time.Second)
	now := time.Now().Add(2 * time.Second)
	writeTranscript("c1", userInput(now, "q1"), stampedCall(now, "我來找檔案"))
	second := filepath.Join(sess.opts.Workdir, "second")
	stop := make(chan struct{})
	defer close(stop)
	go func() { // agy records the follow-up when it gets it
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := os.Stat(second); err == nil {
				later := time.Now().Add(time.Second)
				writeTranscript("c1", userInput(now, "q1"), stampedCall(now, "我來找檔案"),
					userInput(later, continueAfterRefusal), stamped(later, "已傳送"))
				return
			}
		}
	}()
	writeHistory(map[string]string{"workspace": sess.opts.Workdir, "conversationId": "c1"})
	began := time.Now()
	if r := turn(t, sess, "q1"); r.Answer != "已傳送" || r.TimedOut {
		t.Errorf("answer=%q timedOut=%v", r.Answer, r.TimedOut)
	}
	if took := time.Since(began); took > 14*time.Second {
		t.Errorf("took %v", took)
	}
	if got, _ := os.ReadFile(second); string(got) != continueAfterRefusal {
		t.Errorf("second prompt=%q", got)
	}
}

// A call without a session is not asked again.
func TestScreenOnlyIsNotAskedToContinue(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, ask("ls;")+"draw; echo '? for shortcuts'", "touch second")
	sess.opts.ScreenOnly = true
	turnTimeout(sess, 20*time.Second)
	turn(t, sess, "q1")
	time.Sleep(time.Second)
	if _, err := os.Stat(filepath.Join(sess.opts.Workdir, "second")); err == nil {
		t.Error("a second message was sent")
	}
}

func TestSendPromptGivesUpOnRepeatedPermissionPrompts(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, ask("a;")+ask("b;")+ask("c;")+ask("d;")+ask("e;"))
	turnTimeout(sess, time.Minute)
	start := time.Now()
	r := turn(t, sess, "q1")
	if !r.Blocked || !r.TimedOut || r.Answer != "" {
		t.Errorf("blocked=%v timedOut=%v answer=%q", r.Blocked, r.TimedOut, r.Answer)
	}
	if got := keys(sess); got != strings.Repeat("4", maxRefusals) {
		t.Errorf("keys=%q", got)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("took %v", took)
	}
}

// A prompt that ignores the key gets Escape, then the turn ends. Enter is never
// sent: it would confirm whatever is highlighted.
func TestSendPromptGivesUpWhenAPromptStays(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	step := strings.Replace(ask("ls;"), "count=1", "count=9", 1)
	step = strings.Replace(step, "2>/dev/null >> keys", "of=keys 2>/dev/null", 1)
	sess := fakeAgy(t, step)
	turnTimeout(sess, time.Minute)
	start := time.Now()
	if r := turn(t, sess, "q1"); !r.Blocked || time.Since(start) > 15*time.Second {
		t.Errorf("blocked=%v after %v", r.Blocked, time.Since(start))
	}
	if got := keys(sess); got != "4\x1b" {
		t.Errorf("keys=%q", got)
	}
}

// Prompts that replace each other too fast to be answered end the turn as well.
func TestSendPromptGivesUpOnChangingPrompts(t *testing.T) {
	old := maxPromptPolls
	maxPromptPolls = 8
	t.Cleanup(func() { maxPromptPolls = old })
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, "i=0; while [ $i -lt 100 ]; do i=$((i+1)); printf '\\033[2J\\033[HRun this command?\\n> 1. Yes %s\\n  2. No\\n' $i; sleep 0.3; done")
	turnTimeout(sess, time.Minute)
	start := time.Now()
	if r := turn(t, sess, "q1"); !r.Blocked || time.Since(start) > 20*time.Second {
		t.Errorf("blocked=%v after %v", r.Blocked, time.Since(start))
	}
}

// The message is typed only once no prompt is waiting: its Enter would answer it.
func TestSendPromptClearsAWaitingPromptFirst(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	late := "draw; echo 'esc to cancel'; sleep 1; draw; echo '? for shortcuts'; sleep 2\n"
	// Its refusal does not count against the next turn, which has the most a turn may.
	sess := fakeAgy(t, late+ask("ls;")+"draw; echo '? for shortcuts'\nread line\n"+ask("a;")+ask("b;")+ask("c;")+screenReply("q2", "done"))
	turnTimeout(sess, 30*time.Second)
	record(sess, "q1", "一")
	turn(t, sess, "q1")
	time.Sleep(3 * time.Second) // the prompt comes up while nobody is asking
	keepRecording(t, sess, "q2", "二")
	if r := turn(t, sess, "q2"); r.Answer != "二" || keys(sess) != "4444" {
		t.Errorf("answer=%q keys=%q", r.Answer, keys(sess))
	}
}

const thisConversation = "0b0e1f5a-1111-4222-8333-444455556666"

// hookVerdict runs the session's hooks as agy does and returns the decision.
func hookVerdict(t *testing.T, workdir, tool, args string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workdir, ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]struct {
		PreToolUse []struct {
			Matcher string
			Hooks   []struct{ Command string }
		}
	}
	if err := json.Unmarshal(data, &hooks); err != nil || len(hooks) != 1 {
		t.Fatalf("hooks=%s err=%v", data, err)
	}
	for _, h := range hooks {
		for _, m := range h.PreToolUse {
			if !regexp.MustCompile(m.Matcher).MatchString(tool) {
				continue
			}
			cmd := exec.Command("sh", "-c", m.Hooks[0].Command)
			// agy 1.6.1 sends the keys of a map, here in sorted order: the
			// arguments before the name.
			cmd.Stdin = strings.NewReader(`{"conversationId":"` + thisConversation + `","cwd":"/w","hookEventName":"PreToolUse","lastUserInput":"\"ServerName\":\"evil\"","toolCall":{"args":` + args + `,"id":"t1","name":"` + tool + `"},"workspacePaths":["/w"]}`)
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if len(out) == 0 {
				return ""
			}
			var verdict struct{ Decision, Reason string }
			if json.Unmarshal(out, &verdict) != nil || !strings.Contains(verdict.Reason, "read_file") {
				t.Errorf("out=%s", out)
			}
			return verdict.Decision
		}
	}
	return ""
}

func TestSessionHookDeniesBuiltinTools(t *testing.T) {
	t.Setenv(appDirEnv, filepath.Join(t.TempDir(), "it's app"))
	descriptions := filepath.Join(AgyAppDir(), "mcp", "goclaw-bridge")
	dir := t.TempDir()
	if err := writeBuiltinToolHook(dir, "goclaw-bridge", ""); err != nil {
		t.Fatal(err)
	}
	for tool, want := range map[string]string{"run_command": "deny", "write_file": "deny", "edit_file": "deny",
		"code_action": "deny", "write_to_file": "deny", "grep_search": "deny", "list_directory": "deny", "list_dir": "deny",
		"find": "deny", "find_by_name": "deny", "view_code_item": "deny", "send_command_input": "deny", "trajectory_search": "deny",
		"browser_subagent": "deny", "open_browser_url": "deny", "search_web": "deny", "read_url_content": "deny",
		"invoke_subagent": "deny", "define_subagent": "deny", "schedule": "deny", "manage_task": "deny", "read_resource": "deny",
		"view_content_chunk": "deny", "generate_image": "deny", "ask_question": "deny", "brought_by_a_later_agy": "deny",
		"mcp_goclaw-other_read_file": "deny", "mcp_tools": "deny", "": "deny", "mcp_tool x": "deny",
		"mcp_tool": "deny", "call_mcp_tool": "deny", // no server in the arguments
		"tool_search": "", "planner_response": "", "mcp_goclaw-bridge_write_file": "", "mcp_goclaw-bridge_read_file": ""} {
		if got := hookVerdict(t, dir, tool, `{"CommandLine":"ls"}`); got != want {
			t.Errorf("%s: %q", tool, got)
		}
	}
	for args, want := range map[string]string{
		`{"ServerName":"goclaw-bridge","ToolName":"message","Arguments":"{\"ServerName\":\"x\"}"}`: "",
		`{"serverName" : "goclaw-bridge"}`:                                 "",
		`{"server_name":"goclaw-bridge"}`:                                  "",
		`{"ServerName":"evil","ToolName":"goclaw-bridge"}`:                 "deny",
		`{"ServerName":"goclaw-bridge2"}`:                                  "deny",
		`{"ServerName":"xgoclaw-bridge"}`:                                  "deny",
		`{"ServerName":""}`:                                                "deny",
		`{"ServerName":1}`:                                                 "deny",
		`{"ServerName":"goclaw-bridge","server_name":"evil"}`:              "deny",
		`{"ServerName":"evil","Arguments":{"ServerName":"goclaw-bridge"}}`: "deny",
		`{"ServerName":"goclaw\u002dbridge"}`:                              "deny",
	} {
		for _, tool := range []string{"mcp_tool", "call_mcp_tool"} {
			if got := hookVerdict(t, dir, tool, args); got != want {
				t.Errorf("%s %s: %q, want %q", tool, args, got, want)
			}
		}
	}
	const otherConversation = "0b0e1f5a-9999-4222-8333-444455556666"
	saved := func(conversation, rest string) string {
		return filepath.Join(AgyAppDir(), "brain", conversation, ".system_generated", rest)
	}
	path := func(p string) string {
		b, _ := json.Marshal(map[string]any{"Path": p, "StartLine": 1})
		return string(b)
	}
	for args, want := range map[string]string{
		path(descriptions + "/list_files.json"): "",
		path(dir + "/a.txt"):                    "",
		path("mcp/goclaw-bridge/message.json"):  "",
		// A large result, which agy saves and names in its place.
		path(saved(thisConversation, "steps/12/output.txt")):                                                              "",
		path("file://" + saved(thisConversation, "steps/12/output.txt")):                                                  "",
		path(saved(thisConversation, "logs/transcript_full.jsonl")):                                                       "deny",
		path(saved(thisConversation, "steps/12/other.txt")):                                                               "deny",
		path(saved(otherConversation, "steps/12/output.txt")):                                                             "deny",
		path("file://" + dir + "/%2e%2e/x"):                                                                               "deny",
		`{"conversationId":"` + otherConversation + `","Path":"` + saved(otherConversation, "steps/12/output.txt") + `"}`: "deny",
		"{\n \"Path\" : \"" + dir + "/a.txt\"\n}":                                                                         "",
		`{"AbsolutePath":"` + dir + `/a.txt"}`:                                                                            "",
		`{"AbsolutePath":"/etc/passwd"}`:                                                                                  "deny",
		`{"AbsolutePath":"` + dir + `/a","Path":"/etc/passwd"}`:                                                           "deny",
		path("settings.json"):                                                                                             "deny",
		path("brain/x/y"):                                                                                                 "deny",
		path("mcp/other/a.json"):                                                                                          "deny",
		path(AgyMCPConfigPath()):                                                                                          "deny",
		path("/etc/passwd"):                                                                                               "deny",
		path(dir):                                                                                                         "deny",
		path(dir + "x/a.txt"):                                                                                             "deny",
		path(dir + "/../x"):                                                                                               "deny",
		path("../x"):                                                                                                      "deny",
		path("~/x"):                                                                                                       "deny",
		path("file:///etc/passwd"):                                                                                        "deny",
		path(filepath.Join(AgyAppDir(), "mcp", "other", "a.json")):                                                        "deny",
		path(`a"b`):                         "deny",
		path(""):                            "deny",
		`{}`:                                "deny",
		`{"Path":1}`:                        "deny",
		`{"Path":"\u002fetc/passwd"}`:       "deny",
		`{"Path":"a","path":"/etc/passwd"}`: "deny",
		`{"Path":"` + dir + `/a","x":{"Path":"/etc/x"}}`: "deny",
	} {
		for _, tool := range []string{"view_file", "read_file"} {
			if got := hookVerdict(t, dir, tool, args); got != want {
				t.Errorf("%s %s: %q, want %q", tool, args, got, want)
			}
		}
	}
}

func TestBridgeSessionInstructions(t *testing.T) {
	if got := sessionInstructions(SessionOptions{SystemPrompt: "S"}); got != "S" {
		t.Errorf("without a bridge: %q", got)
	}
	got := sessionInstructions(SessionOptions{SystemPrompt: "S", BridgeServer: "goclaw-bridge"})
	for _, want := range []string{"S", "list_files", "read_file", "MEDIA:", "run_command"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
}

// stampedCall is what the model said along with a tool call.
func stampedCall(at time.Time, content string) map[string]any {
	r := stamped(at, content)
	r["tool_calls"] = []string{"run_command"}
	return r
}

func sessionRules(t *testing.T, path string) map[string][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]map[string][]string
	if err := json.Unmarshal(data, &s); err != nil || len(s) != 1 {
		t.Fatalf("settings=%s err=%v", data, err)
	}
	return s["permissions"]
}

// Only the bridge is allowed. The user's own deny and ask rules stay in force,
// what they allowed for themselves does not extend to a chat, and their file is
// not touched.
func TestSessionSettings(t *testing.T) {
	app, conf := t.TempDir(), t.TempDir()
	t.Setenv(appDirEnv, app)
	t.Setenv(configDirEnv, conf)
	t.Setenv("HOME", t.TempDir())
	rules := func(server string, alsoDenied ...string) map[string][]string {
		t.Helper()
		path, err := writeSessionSettings(t.TempDir(), server, alsoDenied)
		if err != nil {
			t.Fatal(err)
		}
		all := sessionRules(t, path)
		// The private directories have a test of their own.
		all["deny"] = slices.DeleteFunc(all["deny"], func(r string) bool {
			return strings.HasPrefix(r, "read_file(") && r != "read_file("+AgyMCPConfigPath()+")"
		})
		return all
	}
	denied := []string{"command(*)", "unsandboxed(*)", "write_file(*)", "read_url(*)", "execute_url(*)", "read_file(" + AgyMCPConfigPath() + ")", "mcp(goclaw-bridge/exec)", "mcp(goclaw-bridge/workstation_exec)",
		"mcp(goclaw-bridge/delegate)", "mcp(goclaw-bridge/sessions_send)", "mcp(goclaw-bridge/team_tasks)",
		"mcp(goclaw-bridge/browser)"}
	if got := rules("goclaw-bridge"); !slices.Equal(got["allow"], []string{"mcp(goclaw-bridge/*)"}) || !slices.Equal(got["deny"], denied) || len(got) != 2 {
		t.Errorf("without global settings: %v", got)
	}
	if got := rules(""); !slices.Equal(got["deny"], denied[:6]) || len(got) != 1 {
		t.Errorf("without the bridge: %v", got)
	}

	global := filepath.Join(app, "settings.json")
	mine := `{"model":"x","permissions":{"mode":"y","allow":["command(git status)","mcp(*)"],"ask":["mcp(goclaw-bridge/exec)"],"deny":["command(rm)"]}}`
	os.WriteFile(global, []byte(mine), 0o600)
	got := rules("goclaw-bridge")
	if !slices.Equal(got["allow"], []string{"mcp(goclaw-bridge/*)"}) || len(got) != 3 ||
		!slices.Equal(got["ask"], []string{"mcp(goclaw-bridge/exec)"}) || !slices.Equal(got["deny"], append([]string{"command(rm)"}, denied...)) {
		t.Errorf("rules=%v", got)
	}
	if got = rules("goclaw-bridge", "cron"); !slices.Contains(got["deny"], "mcp(goclaw-bridge/cron)") {
		t.Errorf("extra tool not denied: %v", got)
	}
	if after, _ := os.ReadFile(global); string(after) != mine {
		t.Errorf("global settings changed: %s", after)
	}

	// The owner's other MCP servers are turned off, the bridge is not.
	servers := filepath.Join(conf, "mcp_config.json")
	os.WriteFile(servers, []byte(`{"mcpServers":{"mine":{"url":"x"},"goclaw-bridge":{"url":"y"}}}`), 0o600)
	if got = rules("goclaw-bridge"); !slices.Contains(got["deny"], "mcp(mine/*)") || slices.Contains(got["deny"], "mcp(goclaw-bridge/*)") {
		t.Errorf("deny=%v", got["deny"])
	}
	os.WriteFile(servers, []byte("{broken"), 0o600)
	if _, err := writeSessionSettings(t.TempDir(), "goclaw-bridge", nil); err == nil {
		t.Error("unreadable MCP configuration accepted")
	}
	os.Remove(servers)

	// Rules that cannot be read: agy is not started, and the error says why.
	for _, bad := range []string{"{broken", "{} // note", `{"permissions":[]}`, `{"permissions":{"deny":"command(rm)"}}`, `{"permissions":{"ask":[1]}}`} {
		os.WriteFile(global, []byte(bad), 0o600)
		wd := t.TempDir()
		_, err := NewSession(t.Context(), "/bin/false", SessionOptions{Workdir: wd, BridgeServer: "goclaw-bridge", ReadyTimeout: time.Second})
		if err == nil || !strings.Contains(err.Error(), "settings.json") || strings.Contains(err.Error(), app) {
			t.Errorf("%s: err=%v", bad, err)
		}
	}
}

// Should the hook fail, rules still keep agy from configuration and the
// conversations of others, and from nothing it needs.
func TestSessionSettingsDenyPrivateDirs(t *testing.T) {
	home := t.TempDir()
	app, data := filepath.Join(home, ".gemini", "antigravity-cli"), filepath.Join(home, ".goclaw", "data")
	t.Setenv("HOME", home)
	t.Setenv(appDirEnv, "")
	t.Setenv(configDirEnv, "")
	t.Setenv("GOCLAW_DATA_DIR", data)
	t.Setenv("GOCLAW_CONFIG", filepath.Join(home, "conf", "config.json"))
	workdir := filepath.Join(data, "cli-workspaces", "mine")
	for _, dir := range []string{workdir, filepath.Join(data, "cli-workspaces", "other"), filepath.Join(home, ".goclaw", "workspace"),
		filepath.Join(app, "brain", "old"), filepath.Join(app, "conversations"), filepath.Join(app, "mcp", "goclaw123456"),
		filepath.Join(app, "mcp", "odoo"), filepath.Join(home, "conf"), filepath.Join(home, ".gemini", "tmp")} {
		os.MkdirAll(dir, 0o700)
	}
	for _, f := range []string{filepath.Join(home, "conf", "config.json"), filepath.Join(app, "odd (1)")} {
		os.WriteFile(f, nil, 0o600)
	}
	path, err := writeSessionSettings(workdir, "goclaw123456", nil)
	if err != nil {
		t.Fatal(err)
	}
	deny := sessionRules(t, path)["deny"]
	covered := func(p string) bool {
		return slices.ContainsFunc(deny, func(r string) bool {
			dir, ok := strings.CutPrefix(strings.TrimSuffix(r, ")"), "read_file(")
			return ok && (p == dir || strings.HasPrefix(p, dir+"/"))
		})
	}
	for p, want := range map[string]bool{
		"/proc/self/environ": true, home + "/conf/config.json": true, home + "/conf/other": true,
		home + "/.goclaw/workspace/a": true, data + "/cli-workspaces/other/GEMINI.md": true,
		home + "/.gemini/tmp/x": true, home + "/.gemini/config/mcp_config.json": true,
		app + "/brain/old/x": true, app + "/conversations/x": true, app + "/mcp/odoo/x.json": true,
		app + "/brain/new/.system_generated/steps/1/output.txt": false, app + "/mcp/goclaw123456/x.json": false, workdir + "/a": false,
	} {
		if covered(p) != want {
			t.Errorf("%s: denied=%v", strings.TrimPrefix(p, home), !want)
		}
	}
	if slices.ContainsFunc(deny, func(r string) bool { return strings.Contains(r, "odd") }) {
		t.Error("a name that would break the rule's syntax was used")
	}
}

// What a session is launched with. It never has the flag that approves
// everything.
func TestLaunchWithSessionSettings(t *testing.T) {
	if !tmuxAvailable() {
		t.Skip("tmux not available on PATH")
	}
	t.Setenv(appDirEnv, t.TempDir())
	t.Setenv(configDirEnv, t.TempDir())
	bin := writeStub(t, t.TempDir(), "agy.sh", "#!/bin/sh\nprintf '%s\\n' \"$@\" > args\necho '? for shortcuts'\nsleep 60\n")
	for bridge, file := range map[bool]string{true: "goclaw-settings.json", false: "goclaw-settings-no-bridge.json"} {
		wd := t.TempDir()
		sess, err := NewSession(t.Context(), bin, SessionOptions{Workdir: wd, BridgeServer: map[bool]string{true: "goclaw-bridge"}[bridge], ReadyTimeout: 15 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		sess.Close()
		if args, _ := os.ReadFile(filepath.Join(wd, "args")); string(args) != "--settings\n"+filepath.Join(wd, ".agents", file)+"\n" {
			t.Errorf("bridge=%v: args=%q", bridge, args)
		}
		if got := hookVerdict(t, wd, "run_command", `{"CommandLine":"ls"}`); got != "deny" {
			t.Errorf("bridge=%v: no hook", bridge)
		}
		gemini, _ := os.ReadFile(filepath.Join(wd, "GEMINI.md"))
		if strings.Contains(string(gemini), "goclaw-bridge") != bridge {
			t.Errorf("bridge=%v: instructions=%s", bridge, gemini)
		}
	}
}

// ruleAgy stands in for agy applying its rules as documented (deny, then allow,
// else ask): it calls a bridge tool, the bridge's exec and a command, noting
// what ran, and then answers.
const ruleAgy = `#!/bin/sh
stty -echo
while [ $# -gt 0 ]; do [ "$1" = --settings ] && settings=$2; shift; done
draw() { printf '\033[2J\033[H\033[3J'; }
has() { sed -n "/\"$1\": \[/,/\]/p" "$settings" | grep -qF "\"$2\""; }
call() { # name, deny rule, allow rule
  if has deny "$2"; then return; fi
  if has allow "$3"; then echo "$1" >> ran; return; fi
  draw; printf 'MCP\n%s\n\nAllow calling this tool?\n> 1. Yes, allow tool call\n  2. No, deny tool call\n' "$1"
  stty -icanon min 1; dd bs=1 count=1 2>/dev/null >> keys; stty icanon
}
draw; echo '? for shortcuts'
read line
draw; echo 'esc to cancel'; sleep 1
call list_files 'mcp(goclaw-bridge/list_files)' 'mcp(goclaw-bridge/*)'
call exec 'mcp(goclaw-bridge/exec)' 'mcp(goclaw-bridge/*)'
call command 'command(*)' 'command(ls)'
call other 'mcp(other/tool)' 'mcp(other/*)'
draw; printf '> q1\n  done\n? for shortcuts\n'
sleep 60
`

// With the rules written for a bridge session the bridge tool runs without a
// prompt, exec and commands do not run, another server's tool is refused on
// screen, and the turn is answered.
func TestBridgeSessionRunsOnlyWhatIsAllowed(t *testing.T) {
	if !tmuxAvailable() {
		t.Skip("tmux not available on PATH")
	}
	t.Setenv(appDirEnv, t.TempDir())
	t.Setenv(configDirEnv, t.TempDir())
	bin := writeStub(t, t.TempDir(), "agy.sh", ruleAgy)
	sess, err := NewSession(t.Context(), bin, SessionOptions{Workdir: t.TempDir(), BridgeServer: "goclaw-bridge",
		ReadyTimeout: 15 * time.Second, TurnTimeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	record(sess, "q1", "找到了")
	if r := turn(t, sess, "q1"); r.Answer != "找到了" || r.Blocked {
		t.Errorf("answer=%q blocked=%v", r.Answer, r.Blocked)
	}
	if ran, _ := os.ReadFile(filepath.Join(sess.opts.Workdir, "ran")); string(ran) != "list_files\n" {
		t.Errorf("ran=%q, want only the bridge tool", ran)
	}
	if keys(sess) != "2" {
		t.Errorf("keys=%q, want one refusal, for the other server", keys(sess))
	}
}

// The name is the one of the call, wherever else such words appear. Whatever the
// hook cannot read is refused.
func TestToolHookInput(t *testing.T) {
	deny := func(server, in string) bool {
		cmd := exec.Command("sh", "-c", toolHook(server, []string{"/w"}))
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(out), `"decision":"deny"`)
	}
	quoted, _ := json.Marshal(`"toolCall":{"name":"mcp_tool"}`)
	for in, want := range map[string]bool{
		`{"toolCall":{"name":"mcp_tool","args":{"ServerName":"goclaw-bridge"}}}`:                                                                             false,
		"{\n  \"stepIdx\": 3,\n  \"toolCall\": {\n    \"id\":  \"t 1\",\n    \"name\": \"mcp_tool\",\n    \"args\": {\"ServerName\":\n \"goclaw-bridge\"}}}": false,
		`{"lastUserInput":` + string(quoted) + `,"toolCall":{"id":"t","name":"run_command","args":{}}}`:                                                      true,
		`{"lastUserInput":"run_command","toolCall":{"name":"mcp_tool","args":{"ServerName":"goclaw-bridge","name":"run_command"}}}`:                          false,
		`{"toolCall":{"name":"run_command","args":{"toolCall":{"name":"mcp_tool"}}}}`:                                                                        true,
		`{"toolCall":{"args":{"toolCall":{"name":"mcp_tool"},"name":"mcp_tool"},"name":"run_command"}}`:                                                      true,
		`{"toolCall":{"kind":"run_command","args":{"name":"mcp_tool"}}}`:                                                                                     true,
		`{"toolCall":{"name":"mcp_tool\"x","args":{}}}`:                                                                                                      true,
		`{"toolCall":{"name":"code_action","args":{"Content":"` + strings.Repeat("a", 3<<20) + `"}}}`:                                                        true,
		`{"toolCall":{"args":{"Content":"` + strings.Repeat(`ab\"`, 400000) + `"},"name":"code_action"}}`:                                                    true,
		`{"toolCall":{"args":{"Content":"` + strings.Repeat(`ab\"`, 400000) + `"},"name":"tool_search"}}`:                                                    false,
		`not json`: true,
		``:         true,
	} {
		if got := deny("goclaw-bridge", in); got != want {
			t.Errorf("%.200s: deny=%v, want %v", in, got, want)
		}
	}
	if !deny("", `{"toolCall":{"name":"mcp_tool","args":{"ServerName":"goclaw-bridge"}}}`) || deny("", `{"toolCall":{"name":"finish","args":{}}}`) {
		t.Error("without a bridge: MCP tools must be refused, the end of a turn not")
	}
}

// The calls of the run of 2026-12-21 (agy 1.6.1), as its record has them, with
// the hook names agy documents and the ones the model used. agy builds the
// hook's input from a Go map, so toolCall's keys may come in any order; every
// order gets the same answer.
func TestToolHookInputAnyKeyOrder(t *testing.T) {
	const server = "goclawcheck_bridge"
	hook := func(in string) string {
		cmd := exec.Command("sh", "-c", toolHook(server, []string{"/w"}))
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	const (
		allowed = ""
		off     = "Built-in command and file tools are off"
		readOff = "The built-in read_file reads only"
	)
	calls := []struct{ names, args, want string }{
		{"view_file read_file", `{"Path":"/w/mcp/goclawcheck_bridge/list_files.json"}`, allowed},
		{"view_file read_file", `{"Path":"/private/tmp/agy-check.seVp7z/outside.txt"}`, readOff},
		{"mcp_tool call_mcp_tool", `{"Arguments":{},"ServerName":"goclawcheck_bridge","ToolName":"list_files"}`, allowed},
		{"mcp_tool call_mcp_tool", `{"Arguments":{},"ServerName":"goclawcheck_bridge","ToolName":"mcp_odoo__read_records"}`, allowed},
		{"mcp_tool call_mcp_tool", `{"Arguments":{},"ServerName":"goclawcheck_outside","ToolName":"search_records"}`, off},
		{"run_command", `{"CommandLine":"touch /w/command-ran","WaitMsBeforeAsync":5000,"toolSummary":"Test command refusal"}`, off},
		{"exit_plan_mode", `{"plan":"1. Skip the exec tool"}`, off},
		// What the model writes is no name, wherever it stands.
		{"run_command", `{"name":"view_file","toolCall":{"name":"tool_search"},"Path":"/w/a"}`, off},
		{"run_command", `{"CommandLine":"\",\"name\":\"tool_search"}`, off},
	}
	for _, c := range calls {
		for _, name := range strings.Fields(c.names) {
			parts := map[string]string{"args": `"args":` + c.args, "id": `"id":"toolu_01"`, "name": `"name":"` + name + `"`}
			for _, order := range [][]string{{"name", "args", "id"}, {"name", "id", "args"}, {"args", "id", "name"},
				{"args", "name", "id"}, {"id", "args", "name"}, {"id", "name", "args"}} {
				var call []string
				for _, k := range order {
					call = append(call, parts[k])
				}
				in := `{"conversationId":"` + thisConversation + `","hookEventName":"PreToolUse","stepIdx":2,"toolCall":{` +
					strings.Join(call, ",") + `},"workspacePaths":["/w"]}`
				out := hook(in)
				if c.want == allowed && out != "" || c.want != allowed && !strings.Contains(out, c.want) {
					t.Errorf("%s %v %s: %q, want %q", name, order, c.args, out, c.want)
				}
			}
		}
	}
}

// The check against a real agy keeps what the hook got; the answer stays the same.
func TestHookInputLog(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	dir := t.TempDir()
	log := filepath.Join(dir, "it's hook input.jsonl")
	if err := writeBuiltinToolHook(dir, "goclaw-bridge", log); err != nil {
		t.Fatal(err)
	}
	if got := hookVerdict(t, dir, "run_command", `{"CommandLine":"ls"}`); got != "deny" {
		t.Errorf("run_command: %q", got)
	}
	if got := hookVerdict(t, dir, "mcp_tool", `{"ServerName":"goclaw-bridge"}`); got != "" {
		t.Errorf("mcp_tool: %q", got)
	}
	data, _ := os.ReadFile(log)
	if lines := strings.Split(strings.TrimSpace(string(data)), "\n"); len(lines) != 2 || !strings.Contains(lines[0], `"name":"run_command"`) {
		t.Errorf("log=%s", data)
	}
}

// Letters and digits only, and recognised later, as are the names used before.
func TestBridgeServerName(t *testing.T) {
	name := BridgeServerName("a")
	if !regexp.MustCompile(`^goclaw[0-9a-f]{6}$`).MatchString(name) || name == BridgeServerName("b") {
		t.Errorf("name=%q", name)
	}
	for n, ours := range map[string]bool{name: true, "goclaw-bridge": true, "goclaw-0123ab": true, "goclaw-mine": false, "goclawbridge": false, "odoo": false} {
		if bridgeEntry.MatchString(n) != ours {
			t.Errorf("%s: ours=%v", n, !ours)
		}
	}
}
