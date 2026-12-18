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
		"command":            {commandPrompt, true, "4"},
		"fewer options":      {"Allow access to this file?\n> 1. Yes, allow access\n  2. No, cancel\n", true, "2"},
		"tool":               {"Allow calling this tool?\n> 1. Yes\n  2. Yes, and always allow tool 'x' (Persist to y)\n  3. No\n", true, "3"},
		"bridge tool":        {bridgePrompt, true, "4"},
		"two plain refusals": {"Run this command?\n> 1. Yes\n  2. No\n  3. No, cancel\n", true, ""},
		"boxed":              {boxed, true, "2"},
		"never a saved rule": {"Run this command?\n> 1. Yes\n  2. No, and always deny for ls (Persist to y)\n", true, ""},
		"never a text entry": {"Run this command?\n> 1. Yes\n  2. No, and tell agy what to do differently\n", true, ""},
		"ready":              {strings.Replace(commandPrompt, busyMarker, readyMarker, 1), false, ""},
		"both markers":       {commandPrompt + "\n" + readyMarker, true, "4"},
		"numbered answer":    {"  要先做哪個？\n  1. Yes 的意思\n  2. No 的意思\n  esc to cancel", false, ""},
		"choice menu":        {"Which city?\n  1. Taipei\n  2. Tokyo\n  ↑/↓ Navigate · enter Select · esc Skip", false, ""},
		"scrolled past":      {commandPrompt + "\n" + strings.Repeat("● 其他工作\n", 10), false, ""},
		"busy":               {"⣻  Loading...\nesc to cancel", false, ""},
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
	sess := fakeAgy(t, step+screenReply("q1", "done"))
	turnTimeout(sess, 30*time.Second)
	record(sess, "q1", "好")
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
	if r := turn(t, sess, "q1"); r.Answer != "已傳送" || r.TimedOut {
		t.Errorf("answer=%q timedOut=%v", r.Answer, r.TimedOut)
	}
	if got, _ := os.ReadFile(second); string(got) != continueAfterRefusal {
		t.Errorf("second prompt=%q", got)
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

// The message is typed only once no prompt is waiting: its Enter would answer it.
func TestSendPromptClearsAWaitingPromptFirst(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	late := "draw; echo 'esc to cancel'; sleep 1; draw; echo '? for shortcuts'; sleep 2\n"
	sess := fakeAgy(t, late+ask("ls;")+"draw; echo '? for shortcuts'\nread line\n"+screenReply("q2", "done"))
	turnTimeout(sess, 30*time.Second)
	record(sess, "q1", "一")
	turn(t, sess, "q1")
	time.Sleep(3 * time.Second) // the prompt comes up while nobody is asking
	record(sess, "q2", "二")
	if r := turn(t, sess, "q2"); r.Answer != "二" || keys(sess) != "4" {
		t.Errorf("answer=%q keys=%q", r.Answer, keys(sess))
	}
}

func TestBridgeSessionHookDeniesBuiltinTools(t *testing.T) {
	dir := t.TempDir()
	syncBuiltinToolHook(dir, true)
	data, err := os.ReadFile(filepath.Join(dir, ".agents", "hooks.json"))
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
		match := regexp.MustCompile(h.PreToolUse[0].Matcher)
		for tool, want := range map[string]bool{"run_command": true, "write_file": true, "edit_file": true,
			// agy reads the bridge's tool descriptions with read_file.
			"read_file": false, "call_mcp_tool": false, "mcp_goclaw-bridge_write_file": false} {
			if match.MatchString(tool) != want {
				t.Errorf("%s: matched=%v", tool, !want)
			}
		}
		out, err := exec.Command("sh", "-c", h.PreToolUse[0].Hooks[0].Command).Output()
		var verdict struct{ Decision, Reason string }
		if err != nil || json.Unmarshal(out, &verdict) != nil || verdict.Decision != "deny" || !strings.Contains(verdict.Reason, "list_files") {
			t.Errorf("out=%s err=%v", out, err)
		}
	}
	syncBuiltinToolHook(dir, false)
	if _, err := os.Stat(filepath.Join(dir, ".agents", "hooks.json")); !os.IsNotExist(err) {
		t.Errorf("hook left behind without a bridge: %v", err)
	}
}

func TestBridgeSessionInstructions(t *testing.T) {
	if got := sessionInstructions(SessionOptions{SystemPrompt: "S"}); got != "S" {
		t.Errorf("without a bridge: %q", got)
	}
	got := sessionInstructions(SessionOptions{SystemPrompt: "S", BridgeTools: true})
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

// Only the bridge is allowed, the user's own rules stay in force and their file
// is not touched.
func TestBridgeSettings(t *testing.T) {
	app := t.TempDir()
	t.Setenv(appDirEnv, app)
	denied := []string{"command(*)", "write_file(*)", "read_file(" + AgyMCPConfigPath() + ")", "mcp(goclaw-bridge/exec)", "mcp(goclaw-bridge/workstation_exec)",
		"mcp(goclaw-bridge/delegate)", "mcp(goclaw-bridge/sessions_send)", "mcp(goclaw-bridge/team_tasks)",
		"mcp(goclaw-bridge/browser)"}
	if got := sessionRules(t, writeBridgeSettings(t.TempDir(), nil)); !slices.Equal(got["allow"], []string{"mcp(goclaw-bridge/*)"}) || !slices.Equal(got["deny"], denied) || len(got) != 2 {
		t.Errorf("without global settings: %v", got)
	}

	global := filepath.Join(app, "settings.json")
	mine := `{"model":"x","permissions":{"allow":["command(git status)"],"ask":["mcp(goclaw-bridge/exec)"],"deny":["command(rm)"]}}`
	os.WriteFile(global, []byte(mine), 0o600)
	got := sessionRules(t, writeBridgeSettings(t.TempDir(), nil))
	if !slices.Equal(got["allow"], []string{"command(git status)", "mcp(goclaw-bridge/*)"}) ||
		!slices.Equal(got["ask"], []string{"mcp(goclaw-bridge/exec)"}) || !slices.Equal(got["deny"], append([]string{"command(rm)"}, denied...)) {
		t.Errorf("rules=%v", got)
	}
	got = sessionRules(t, writeBridgeSettings(t.TempDir(), []string{"cron"}))
	if !slices.Contains(got["deny"], "mcp(goclaw-bridge/cron)") {
		t.Errorf("extra tool not denied: %v", got)
	}
	if after, _ := os.ReadFile(global); string(after) != mine {
		t.Errorf("global settings changed: %s", after)
	}

	os.WriteFile(global, []byte("{broken"), 0o600)
	if path := writeBridgeSettings(t.TempDir(), nil); path != "" {
		t.Error("rules we cannot read must not be replaced")
	}
}

// The launch line carries the settings only for a session with the bridge, and
// never the flag that approves everything.
func TestLaunchWithBridgeSettings(t *testing.T) {
	if !tmuxAvailable() {
		t.Skip("tmux not available on PATH")
	}
	t.Setenv(appDirEnv, t.TempDir())
	bin := writeStub(t, t.TempDir(), "agy.sh", "#!/bin/sh\nprintf '%s\\n' \"$@\" > args\necho '? for shortcuts'\nsleep 60\n")
	for _, bridge := range []bool{true, false} {
		wd := t.TempDir()
		sess, err := NewSession(t.Context(), bin, SessionOptions{Workdir: wd, BridgeTools: bridge, ReadyTimeout: 15 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		sess.Close()
		want := "\n"
		if bridge {
			want = "--settings\n" + filepath.Join(wd, ".agents", "goclaw-settings.json") + "\n"
		}
		if args, _ := os.ReadFile(filepath.Join(wd, "args")); string(args) != want {
			t.Errorf("bridge=%v: args=%q want %q", bridge, args, want)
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
	bin := writeStub(t, t.TempDir(), "agy.sh", ruleAgy)
	sess, err := NewSession(t.Context(), bin, SessionOptions{Workdir: t.TempDir(), BridgeTools: true,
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
