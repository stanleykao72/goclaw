package agycli

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// permission.go keeps a turn from waiting on agy's "Run this command?" prompts,
// which nobody can answer on a chat channel. A prompt is always refused, never
// approved. Enter is never pressed on one: it confirms the highlighted option,
// which starts out as "Yes".

const (
	// maxRefusals is how many prompts one turn may raise before it is ended.
	maxRefusals = 3
	// refusalPolls is how many polls a prompt is given to react to a key.
	refusalPolls = 3
	// maxPromptPolls bounds an unbroken run of prompts, whatever they show.
	maxPromptPolls = 40
)

// refusalWait replaces the usual grace period for an answer once agy has
// stopped after a refusal and its conversation holds no finished one.
const refusalWait = 3 * time.Second

// continueAfterRefusal is sent once when agy stops at a refusal.
const continueAfterRefusal = "That action needs an approval nobody can give here, so it was refused. " +
	"Do not try it again. Carry on with my previous message another way, using the goclaw-bridge tools if you have them " +
	"(list_files, read_file, message). Do not repeat steps that are already done. " +
	"Reply in the language of my previous message."

type permissionPrompt struct {
	refusal string // number of the plain "No" option, "" when there is none
	text    string // what the prompt shows, to tell one from the next
}

var (
	promptHeader   = regexp.MustCompile(`^(Requesting permission for\b|(Run|Allow)\b.*\?$)`)
	promptOption   = regexp.MustCompile(`^(?:[>❯›▸●] *)?([1-9])\. +(.+)$`)
	promptYes      = regexp.MustCompile(`^Yes\b`)
	promptNo       = regexp.MustCompile(`^No\b`)
	promptPlainNo  = regexp.MustCompile(`^No(, (cancel|deny)\b.*)?$`)
	promptBoxEdges = "│| \t"
)

// findPermissionPrompt looks for a prompt waiting at the bottom of the visible
// screen: a header or question, then options numbered from a "Yes" to a "No".
func findPermissionPrompt(screen string) (permissionPrompt, bool) {
	// Both markers at once count as busy, as in classifyState.
	if strings.Contains(screen, readyMarker) && !strings.Contains(screen, busyMarker) {
		return permissionPrompt{}, false
	}
	var lines []string
	for _, l := range screenLines(screen) {
		if l = strings.Trim(l, promptBoxEdges); l != "" && !isBoxDrawingOnly(l) {
			lines = append(lines, l)
		}
	}
	// The last option "1." starts the block.
	first := -1
	for i, l := range lines {
		if m := promptOption.FindStringSubmatch(l); m != nil && m[1] == "1" {
			first = i
		}
	}
	if first < 0 || !promptYes.MatchString(promptOption.FindStringSubmatch(lines[first])[2]) {
		return permissionPrompt{}, false
	}
	p, last, refusable, plain := permissionPrompt{}, first, false, 0
	for i := first; i < len(lines); i++ {
		m := promptOption.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		last = i
		refusable = refusable || promptNo.MatchString(m[2])
		if promptPlainNo.MatchString(m[2]) && !strings.Contains(m[2], "always") {
			p.refusal = m[1]
			plain++
		}
	}
	if plain > 1 {
		p.refusal = "" // unclear which one
	}
	// Only a footer follows a prompt that is waiting.
	if !refusable || len(lines)-1-last > 5 {
		return permissionPrompt{}, false
	}
	// From the topmost header: "Requesting permission for" names the action.
	for i, l := range lines[:first] {
		if promptHeader.MatchString(l) {
			p.text = strings.Join(lines[i:last+1], "\n")
			return p, true
		}
	}
	return permissionPrompt{}, false
}

// permissionGuard refuses the prompts of one turn.
type permissionGuard struct {
	session *Session
	quoted  bool // the message itself quotes a prompt, so one on screen proves nothing

	current string // prompt on screen
	polls   int    // how long it has been there
	run     int    // polls in a row with any prompt
	refused int
	blocked bool // the turn cannot go on
}

// check looks at the screen and moves a waiting prompt one step towards being
// refused. It reports whether a prompt is there.
func (g *permissionGuard) check() bool {
	if g.quoted || g.blocked {
		return false
	}
	screen, err := tmuxCaptureScreen(g.session.name)
	if err != nil {
		return false
	}
	p, shown := findPermissionPrompt(screen)
	if !shown {
		g.current, g.polls, g.run = "", 0, 0
		return false
	}
	if p.text != g.current {
		g.current, g.polls = p.text, 0
	}
	g.polls++
	if g.run++; g.run > maxPromptPolls {
		g.block("prompts without a break")
		return true
	}
	switch g.polls {
	case 1: // may still be drawing
	case 2:
		if g.refused == maxRefusals {
			g.block("too many prompts")
			break
		}
		g.refused++
		slog.Warn("agycli: refusing a permission prompt", "refused", g.refused, "has_refusal_option", p.refusal != "")
		if p.refusal == "" {
			_ = tmuxSendKey(g.session.name, "Escape")
			break
		}
		_ = tmuxSendKeys(g.session.name, p.refusal, false)
	case 2 + refusalPolls:
		slog.Warn("agycli: the prompt is still there, pressing Escape")
		_ = tmuxSendKey(g.session.name, "Escape")
	case 2 + 2*refusalPolls:
		g.block("the prompt stays")
	}
	return true
}

func (g *permissionGuard) block(reason string) {
	g.blocked = true
	slog.Warn("agycli: ending the turn, agy keeps asking for permission", "reason", reason, "refused", g.refused)
}

// clearWaiting refuses a prompt that came up between turns, then waits for agy
// to be ready: a message typed over a prompt would answer it.
func (g *permissionGuard) clearWaiting(ctx context.Context, timeout time.Duration) error {
	if !g.check() {
		return nil
	}
	if err := g.session.pollUntilReady(ctx, timeout, false, false, g); err != nil {
		return err
	}
	g.refused = 0 // not counted against the turn about to start
	return nil
}

// startTurn is called before message is typed.
func (g *permissionGuard) startTurn(message string) {
	g.quoted = strings.Contains(unspaced(message), unspaced("Requesting permission for"))
}

// agyBridgeDirective goes into GEMINI.md when the session has the bridge.
const agyBridgeDirective = "\n\n# Files and commands\n" +
	"Your working directory is an empty scratch folder. The user's files are NOT there and NOT anywhere you can find " +
	"with your built-in tools. To find, read or send files use ONLY the tools of the goclaw-bridge MCP server:\n" +
	"- find a file: list_files (omit the path for the top folder)\n" +
	"- read a file: read_file of goclaw-bridge\n" +
	"- create or change a file: write_file or edit of goclaw-bridge\n" +
	"- make an Excel file: create_spreadsheet, if it is listed\n" +
	"- send a file to the user: message with action \"send\" and message \"MEDIA:<path from list_files>\"\n" +
	"Never use the built-in run_command, write_file or edit_file: they are refused here, and so is the exec " +
	"tool. Commands cannot be run at all; do the task another way or say that it cannot be done. The built-in read_file is " +
	"only for reading the descriptions of MCP tools."

// bridgeToolRule lets agy call the bridge's tools without asking. GoClaw checks
// every bridge call itself, against the rights of the person who asked. It
// covers no built-in tool and no other MCP server.
const bridgeToolRule = "mcp(" + bridgeServerName + "/*)"

// BridgeToolsDenied are the bridge tools that can run commands on the host,
// directly or through another agent, or act from inside the host's network
// (browser). The bridge itself refuses them to agy, and
// every tool or external server not listed there (internal/mcp, bridge_agy.go);
// these rules say so to agy as well. agy applies deny before allow.
var BridgeToolsDenied = []string{"exec", "workstation_exec", "delegate", "sessions_send", "team_tasks", "browser"}

// deniedRules turns off, without a prompt, what must not run in a chat session.
// Auto mode would otherwise run some commands and edits without asking.
func deniedRules(alsoDenied []string) []string {
	// The MCP config holds the gateway's token.
	rules := []string{"command(*)", "write_file(*)", "read_file(" + AgyMCPConfigPath() + ")"}
	for _, tool := range slices.Concat(BridgeToolsDenied, alsoDenied) {
		rules = append(rules, "mcp("+bridgeServerName+"/"+tool+")")
	}
	return rules
}

// addRules appends the rules missing from a permission list.
func addRules(permissions map[string]any, list string, rules ...string) {
	have, _ := permissions[list].([]any)
	for _, r := range rules {
		if !slices.Contains(have, any(r)) {
			have = append(have, r)
		}
	}
	permissions[list] = have
}

// writeBridgeSettings writes the file given to agy as --settings, which holds
// for that process only and is never saved. agy's documentation does not say
// whether such a list adds to the global one or replaces it, so the user's own
// rules are repeated: a deny or ask rule of theirs must not be lost, and still
// wins over the added rule. alsoDenied
// names further bridge tools to turn off. Returns "" when the rule cannot be given safely.
func writeBridgeSettings(workdir string, alsoDenied []string) string {
	permissions := map[string]any{}
	data, err := os.ReadFile(filepath.Join(AgyAppDir(), "settings.json"))
	if err != nil && !os.IsNotExist(err) {
		slog.Warn("agycli: agy settings unreadable, bridge tools will ask for permission", "error", err)
		return ""
	}
	if len(data) > 0 {
		var global struct {
			Permissions map[string]any `json:"permissions"`
		}
		if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &global); err != nil {
			slog.Warn("agycli: agy settings not understood, bridge tools will ask for permission", "error", err)
			return ""
		}
		if global.Permissions != nil {
			permissions = global.Permissions
		}
	}
	addRules(permissions, "allow", bridgeToolRule)
	addRules(permissions, "deny", deniedRules(alsoDenied)...)

	path := filepath.Join(workdir, ".agents", "goclaw-settings.json")
	data, err = json.MarshalIndent(map[string]any{"permissions": permissions}, "", "  ")
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		slog.Warn("agycli: failed to write the session settings, bridge tools will ask for permission", "error", err)
		return ""
	}
	return path
}

// sessionInstructions is the system prompt plus what the session's tools need.
func sessionInstructions(o SessionOptions) string {
	if o.BridgeTools {
		return o.SystemPrompt + agyBridgeDirective
	}
	return o.SystemPrompt
}

// builtinToolHook has agy refuse its own command and file-changing tools before
// any permission check, so no prompt comes up and the model reads why. It is a
// workspace hook: the user's global settings and rules stay as they are, and a
// hook that fails to run only leaves agy's normal checks. The built-in
// read_file stays, because agy reads the descriptions of MCP tools with it.
const builtinToolHook = `{
  "goclaw-bridge-only": {
    "PreToolUse": [
      {
        "matcher": "^(run_command|write_file|edit_file)$",
        "hooks": [{"command": %COMMAND%, "timeout": 10}]
      }
    ]
  }
}
`

const builtinToolRefusal = `{"decision":"deny","reason":"Built-in command and file tools are off in this session. ` +
	`Use the goclaw-bridge MCP tools: list_files to find files, read_file, write_file, edit, and message with MEDIA:<path> to send a file."}`

// syncBuiltinToolHook writes the hook for a session with the bridge and removes
// it for one without, which has no other tools. A failure is not fatal: prompts
// are still refused.
func syncBuiltinToolHook(workdir string, bridge bool) {
	path := filepath.Join(workdir, ".agents", "hooks.json")
	if !bridge {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			slog.Warn("agycli: failed to remove the tool hook", "error", err)
		}
		return
	}
	command, err := json.Marshal("printf '%s' " + shellSingleQuote(builtinToolRefusal))
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = os.WriteFile(path, []byte(strings.Replace(builtinToolHook, "%COMMAND%", string(command), 1)), 0o600)
	}
	if err != nil {
		slog.Warn("agycli: failed to write the tool hook", "error", err)
	}
}
