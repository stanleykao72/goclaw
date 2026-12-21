package agycli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// permission.go keeps a turn from waiting on agy's "Run this command?" prompts,
// which nobody can answer on a chat channel. A prompt is always refused, never
// approved, and a screen that is neither agy at work nor agy waiting for a
// message is taken for one. Enter is never pressed on one: it confirms the highlighted option,
// which starts out as "Yes".

const (
	// maxRefusals is how many prompts one turn may raise before it is ended.
	maxRefusals = 3
	// refusalPolls is how many polls a prompt is given to react to a key.
	refusalPolls = 3
	// How many polls a screen has to stay before anything is pressed: a prompt
	// read in full, a screen with neither footer, and text that looks like a
	// prompt but may be an answer or a message quoting one. The last must not
	// change at all, as agy's screen does while it works.
	surePolls    = 2
	unknownPolls = 5
	doubtPolls   = 10
)

// maxPromptPolls bounds an unbroken run of prompts, whatever they show.
var maxPromptPolls = 40

// refusalWait replaces the usual grace period for an answer once agy has
// stopped after a refusal and its conversation holds no finished one.
const refusalWait = 3 * time.Second

// clearingTimeout bounds getting rid of a prompt left from before the turn.
const clearingTimeout = 45 * time.Second

// continueAfterRefusal is sent once when agy stops at a refusal.
const continueAfterRefusal = "That action needs an approval nobody can give here, so it was refused. " +
	"Do not try it again. Carry on with my previous message another way, using the goclaw-bridge tools if you have them " +
	"(list_files, read_file, message). Do not repeat steps that are already done. " +
	"Reply in the language of my previous message."

type permissionPrompt struct {
	refusal string // number of the plain "No" option, "" when there is none
	text    string // what the prompt shows, to tell one from the next
	asks    string // the question above the options
	sure    bool   // drawn as agy draws its prompts
}

var (
	promptHeader   = regexp.MustCompile(`^(Requesting permission for\b|(Run|Allow)\b.*\?$)`)
	promptOption   = regexp.MustCompile(`^(?:[>❯›▸●] *)?([1-9])\. +(.+)$`)
	promptEcho     = regexp.MustCompile(`^[>❯›▸] *\S`)
	promptYes      = regexp.MustCompile(`^Yes\b`)
	promptNo       = regexp.MustCompile(`^No\b`)
	promptPlainNo  = regexp.MustCompile(`^No(, (cancel|deny)\b.*)?$`)
	promptBoxEdges = "│| \t"
)

// findPermissionPrompt looks for a prompt waiting at the bottom of the visible
// screen: a header or question, then options numbered from a "Yes" to a "No".
func findPermissionPrompt(screen string) (permissionPrompt, bool) {
	if takesInput(screen) {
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
	highlighted, ordered, next := false, true, 1
	for i := first; i < len(lines); i++ {
		m := promptOption.FindStringSubmatch(lines[i])
		if m == nil {
			if promptEcho.MatchString(lines[i]) {
				return permissionPrompt{}, false // a message was typed after it
			}
			continue
		}
		last = i
		highlighted = highlighted || promptEcho.MatchString(lines[i])
		ordered = ordered && m[1] == strconv.Itoa(next)
		next++
		refusable = refusable || promptNo.MatchString(m[2])
		if promptPlainNo.MatchString(m[2]) && !strings.Contains(m[2], "always") {
			p.refusal = m[1]
			plain++
		}
	}
	if plain > 1 || !ordered {
		p.refusal = "" // unclear which one
	}
	if first > 0 {
		p.asks = lines[first-1]
		p.sure = highlighted && promptHeader.MatchString(p.asks)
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

// waitingPrompt finds what on the screen waits for a key, and how many polls it
// has to stay there before one is pressed.
func (g *permissionGuard) waitingPrompt(screen string) (permissionPrompt, int, bool) {
	if p, shown := findPermissionPrompt(screen); shown {
		if p.sure && !strings.Contains(g.message, unspaced(p.asks)) {
			return p, surePolls, true
		}
		return permissionPrompt{text: screen}, doubtPolls, true
	}
	if takesInput(screen) {
		return permissionPrompt{}, 0, false
	}
	if isAwaitingInput(bottomLines(screen)) {
		return permissionPrompt{text: "menu"}, surePolls, true
	}
	return permissionPrompt{text: "unknown"}, unknownPolls, !strings.Contains(screen, busyMarker)
}

// permissionGuard refuses the prompts of one turn.
type permissionGuard struct {
	session *Session
	message string // the turn's message without spaces: it may quote a prompt

	current string // prompt on screen
	polls   int    // how long it has been there
	run     int    // polls in a row with any prompt
	refused int
	blocked bool // the turn cannot go on
}

// check looks at the screen and moves a waiting prompt one step towards being
// refused. It reports whether a prompt is there.
func (g *permissionGuard) check() bool {
	if g.blocked {
		return false
	}
	screen, err := tmuxCaptureScreen(g.session.name)
	if err != nil {
		return false
	}
	p, wait, shown := g.waitingPrompt(screen)
	if !shown {
		g.current, g.polls, g.run = "", 0, 0
		return false
	}
	if p.text != g.current {
		g.current, g.polls = p.text, 0
	}
	g.polls++
	if wait == doubtPolls && g.polls < wait {
		return false
	}
	if g.run++; g.run > maxPromptPolls {
		g.block("prompts without a break")
		return true
	}
	switch g.polls {
	case wait:
		if g.refused == maxRefusals {
			g.block("too many prompts")
			break
		}
		g.refused++
		slog.Warn("agycli: refusing a permission prompt", "refused", g.refused,
			"recognised", p.sure, "has_refusal_option", p.refusal != "")
		if p.refusal == "" {
			_ = tmuxSendKey(g.session.name, "Escape")
			break
		}
		_ = tmuxSendKeys(g.session.name, p.refusal, false)
	case wait + refusalPolls:
		slog.Warn("agycli: the prompt is still there, pressing Escape")
		_ = tmuxSendKey(g.session.name, "Escape")
	case wait + 2*refusalPolls:
		g.block("the prompt stays")
	}
	return true
}

func (g *permissionGuard) block(reason string) {
	g.blocked = true
	slog.Warn("agycli: ending the turn, agy keeps asking for permission", "reason", reason, "refused", g.refused)
}

// clearWaiting refuses a prompt that came up between turns, then waits for agy
// to be ready: a message typed over a prompt would answer it. Its error is
// ErrNotSent unless the caller gave up.
func (g *permissionGuard) clearWaiting(ctx context.Context) error {
	if !g.check() {
		return nil
	}
	if err := g.session.pollUntilReady(ctx, clearingTimeout, false, false, g); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	g.refused = 0 // not counted against the turn about to start
	return nil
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
	"tool. Commands cannot be run at all; do the task another way or say that it cannot be done. The built-in read_file " +
	"reads only the descriptions of the goclaw-bridge tools and the output.txt a large result was saved to; everything else is refused.\n" +
	"When a result says that it was truncated, read the whole output.txt it names before you answer, or ask for less at a time. " +
	"If you cannot, say that you have seen only a part. Never present a part as the complete result."

// bridgeToolRule lets agy call the bridge's tools without asking. GoClaw checks
// every bridge call itself, against the rights of the person who asked. It
// covers no built-in tool and no other MCP server.
func bridgeToolRule(server string) string { return "mcp(" + server + "/*)" }

// BridgeToolsDenied are the bridge tools that can run commands on the host,
// directly or through another agent, or act from inside the host's network
// (browser). The bridge itself refuses them to agy, and
// every tool or external server not listed there (internal/mcp, bridge_agy.go);
// these rules say so to agy as well. agy applies deny before allow.
var BridgeToolsDenied = []string{"exec", "workstation_exec", "delegate", "sessions_send", "team_tasks", "browser"}

// privateInHome are the private files and directories in the home directory.
var privateInHome = []string{".gemini", ".goclaw", ".ssh", ".gnupg", ".aws", ".azure", ".config", ".docker", ".kube",
	".netrc", ".git-credentials", ".npmrc", ".pgpass", ".env", ".env.local"}

// deniedRules turns off, without a prompt, what must not run in a chat session.
// Auto mode would otherwise run some commands and edits without asking.
// The other servers of agy's global MCP file belong to its owner, not to the
// people in a chat.
func deniedRules(workdir, server string, alsoDenied []string) ([]string, error) {
	// The MCP config holds the gateway's token.
	rules := []string{"command(*)", "unsandboxed(*)", "write_file(*)", "read_url(*)", "execute_url(*)", "read_file(" + AgyMCPConfigPath() + ")"}
	if server != "" {
		for _, tool := range slices.Concat(BridgeToolsDenied, alsoDenied) {
			rules = append(rules, "mcp("+server+"/"+tool+")")
		}
	}
	var known struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := readJSON(AgyMCPConfigPath(), &known); err != nil {
		return nil, fmt.Errorf("agycli: agy's MCP configuration cannot be read, so its other servers cannot be turned off: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(known.Servers)) {
		if name != server {
			rules = append(rules, "mcp("+name+"/*)")
		}
	}
	for _, path := range privatePaths(workdir, server) {
		if !strings.ContainsAny(path, "()*\n") { // the syntax of a rule knows no quoting
			rules = append(rules, "read_file("+path+")")
		}
	}
	return rules, nil
}

// privatePaths are the files and directories the built-in read_file must not
// reach even if the hook fails, which agy takes for consent: keys, the
// configuration of the gateway and of agy, other sessions and conversations.
func privatePaths(workdir, server string) []string {
	app := AgyAppDir()
	keep := []string{workdir, filepath.Join(app, "brain")}
	if server != "" {
		keep = append(keep, filepath.Join(app, "mcp", server))
	}
	dirs := []string{"/etc", "/proc", app, AgyConfigDir(), os.Getenv("GOCLAW_DATA_DIR")}
	if home, err := os.UserHomeDir(); err == nil {
		for _, name := range privateInHome {
			dirs = append(dirs, filepath.Join(home, name))
		}
	}
	if file, err := filepath.Abs(cmp.Or(os.Getenv("GOCLAW_CONFIG"), "config.json")); err == nil {
		if _, err := os.Stat(file); err == nil {
			dirs = append(dirs, filepath.Dir(file))
		}
	}
	var out []string
	for _, dir := range dirs {
		if dir != "" {
			out = append(out, pathsAround(dir, keep)...)
		}
	}
	// The directory of this session's own conversation, which holds its large
	// results, does not exist yet: those that do belong to others.
	entries, _ := os.ReadDir(filepath.Join(app, "brain"))
	for _, e := range entries {
		out = append(out, filepath.Join(app, "brain", e.Name()))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// pathsAround covers dir but for what is in keep.
func pathsAround(dir string, keep []string) []string {
	inside := func(path, dir string) bool {
		rel, err := filepath.Rel(dir, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
	}
	if slices.ContainsFunc(keep, func(k string) bool { return inside(dir, k) }) {
		return nil
	}
	if !slices.ContainsFunc(keep, func(k string) bool { return inside(k, dir) }) {
		return []string{dir}
	}
	var out []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		out = append(out, pathsAround(filepath.Join(dir, e.Name()), keep)...)
	}
	return out
}

// withReal is dir and, if that differs, where it really is.
func withReal(dir string) []string {
	if real, err := filepath.EvalSymlinks(dir); err == nil && real != dir {
		return []string{dir, real}
	}
	return []string{dir}
}

// readJSON reads a file that need not exist.
func readJSON(path string, into any) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || err == nil && len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err == nil {
		err = json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), into)
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err // without the host path: the caller's error may be shown
	}
	return err
}

// writeSessionSettings writes the file given to agy as --settings, which holds
// for that process only and is never saved: what is turned off and, with the
// bridge, that the tools of server, its bridge, need no approval. The user's own deny and ask rules are
// repeated, because agy's documentation does not say whether such a list adds to
// the global one or replaces it. Their allow rules are not: they were given for
// work of their own, not to the people in a chat. alsoDenied names further
// bridge tools to turn off. Rules that cannot be read are an error.
func writeSessionSettings(workdir, server string, alsoDenied []string) (string, error) {
	var global struct {
		Permissions struct {
			Ask  []string `json:"ask"`
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := readJSON(filepath.Join(AgyAppDir(), "settings.json"), &global); err != nil {
		return "", fmt.Errorf("agycli: agy is not started because the permission rules in its settings.json cannot be read; "+
			"the file must be plain JSON with lists of strings for permissions.ask and permissions.deny: %w", err)
	}
	denied, err := deniedRules(workdir, server, alsoDenied)
	if err != nil {
		return "", err
	}
	permissions := map[string][]string{"deny": global.Permissions.Deny}
	for _, r := range denied {
		if !slices.Contains(permissions["deny"], r) {
			permissions["deny"] = append(permissions["deny"], r)
		}
	}
	if len(global.Permissions.Ask) > 0 {
		permissions["ask"] = global.Permissions.Ask
	}
	name := "goclaw-settings-no-bridge.json"
	if server != "" {
		name, permissions["allow"] = "goclaw-settings.json", []string{bridgeToolRule(server)}
	}
	path := filepath.Join(workdir, ".agents", name)
	data, err := json.MarshalIndent(map[string]any{"permissions": permissions}, "", "  ")
	if err == nil {
		err = replaceFile(path, data)
	}
	if err != nil {
		return "", fmt.Errorf("agycli: cannot write the session settings: %w", err)
	}
	return path, nil
}

// replaceFile writes path so that a reader never sees half of it.
func replaceFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	return err
}

// sessionInstructions is the system prompt plus what the session's tools need.
func sessionInstructions(o SessionOptions) string {
	if o.BridgeServer != "" {
		return o.SystemPrompt + strings.ReplaceAll(agyBridgeDirective, "goclaw-bridge", o.BridgeServer)
	}
	return o.SystemPrompt
}

// The hook has agy refuse its own tools before any permission check, so no
// prompt comes up and the model reads why. It is a workspace hook: the user's
// global settings and rules stay as they are. agy goes on as if there were no
// hook when one fails, so the rules in writeSessionSettings have to hold alone.
const (
	toolsOff = `{"decision":"deny","reason":"Built-in command and file tools are off in this session. ` +
		`Use the goclaw-bridge MCP tools: list_files to find files, read_file, write_file, edit, and message with MEDIA:<path> to send a file."}`
	readOff = `{"decision":"deny","reason":"The built-in read_file reads only the descriptions of the goclaw-bridge tools and the output.txt a large result was saved to. ` +
		`Read the user's files with the read_file tool of the goclaw-bridge MCP server."}`
)

// toolsOn are the steps of agy that stay on; any other is refused, also one a
// later agy brings. Hooks get the step types agy 1.6.0 describes in the help it
// carries. These look up a tool or only belong to the conversation itself. The
// bridge's tools and the limited file reader are added in toolHook.
var toolsOn = []string{"tool_search", "planner_response", "user_input", "system_message", "ephemeral_message",
	"error_message", "checkpoint", "finish"}

// toolName prints the name of the tool a hook is called for: the "name" directly
// in the "toolCall" object of the top level. agy builds its input from a Go map,
// so the keys come in any order, and "args", which the model writes, may come
// first; words inside a string or deeper down are no match. It prints nothing
// when unsure: a second name or toolCall, a name that is not a plain word, input
// that does not end where it began. The input is split at the quotes, which
// leaves strings and what is between them in turn; a quote after an odd number
// of backslashes is part of the string, which is then kept as just a quote: it
// can be no word looked for, and long text full of quotes is not copied over and
// over. Line breaks, which agy does not send,
// would be fields of their own in some awks, so they become spaces first. It
// takes linear time: a hook that runs out of time lets the tool run.
const toolName = `tr '\n\r' '  ' | LC_ALL=C awk '{ s = s $0 " " } END { n = split(s, a, "\""); d = 0; o = 0; c = 0; t = 0; u = 0; k = ""; nm = ""; for (i = 1; i <= n; i++) { x = a[i]; if (o) { if (!q) v = v x; if (i < n && match(x, /\\+$/) && RLENGTH % 2) { q = 1; v = "\""; continue } o = 0; continue } if (i > 1) { if (x ~ /^[ \t]*:/) { k = ""; if (x ~ /^[ \t]*:[ \t]*$/) { k = v; kd = e } if (v == "toolCall" && e == 1) { if (u || x !~ /^[ \t]*:[ \t]*[{]/) exit; t = u = 1 } } else { if (k == "name" && kd == 2 && t) { c++; nm = v } k = "" } } if (x ~ /[][{}]/) { y = x; d += gsub(/[{[]/, "", y); y = x; d -= gsub(/[]}]/, "", y); if (d < 2) t = 0 } if (i < n) { o = 1; v = ""; q = 0; e = d } } if (!o && d == 0 && c == 1 && nm ~ /^[A-Za-z0-9_.-]+$/) print nm }'`

// calledServers prints the MCP servers the arguments name, ownConversation the id of
// agy's conversation. A caller wants exactly one. Such words inside a string are
// no match: the quotes around them are escaped there.
const (
	calledServers   = `tr '\n' ' ' | grep -iEo '"server_?name"[[:space:]]*:[[:space:]]*"[^"]*"' | sed 's/.*"\([^"]*\)"$/\1/' | sort -u`
	ownConversation = `tr '\n' ' ' | grep -Eo '"conversationId"[[:space:]]*:[[:space:]]*"[0-9a-f-]{36}"' | sed 's/.*"\([^"]*\)"$/\1/' | sort -u`
)

// toolHook is the command agy runs before every tool. No output leaves the call
// to the permission rules. Without a bridge its tools are refused as well.
func toolHook(server string, readDirs []string) string {
	on, named := slices.Clone(toolsOn), "goclaw-bridge"
	if server != "" {
		named = server
		on = append(on, shellSingleQuote("mcp_"+server+"_")+"*")
	}
	refuse := `printf '%s' ` + shellSingleQuote(strings.ReplaceAll(toolsOff, "goclaw-bridge", named))
	return `in=$(cat); n=$(printf '%s' "$in" | ` + toolName + `) || n=; case "$n" in ` + strings.Join(on, "|") + `) ;; ` +
		`mcp_tool|call_mcp_tool) s=$(printf '%s' "$in" | ` + calledServers + `) || s=; ` +
		`[ "$s" = ` + shellSingleQuote(server) + ` ] && [ -n "$s" ] || ` + refuse + ` ;; ` +
		`view_file|read_file) printf '%s' "$in" | { ` + readHook(named, readDirs) + `; } ;; ` +
		`*) ` + refuse + ` ;; esac; exit 0`
}

// readHook lets the built-in read_file through in the given directories only. agy
// needs it for the descriptions of MCP tools and for a large result, which it
// saves in the conversation's directory and shows in part, and by itself reads any file of the
// account without asking. It refuses whatever it is not sure of: anything but
// one plain path.
func readHook(server string, dirs []string) string {
	deny := "printf '%s' " + shellSingleQuote(strings.ReplaceAll(readOff, "goclaw-bridge", server))
	// agy shows these descriptions relative to its own directory, which also holds
	// other conversations and its settings.
	allowed := []string{shellSingleQuote("mcp/"+server) + "/*"}
	for _, dir := range dirs {
		allowed = append(allowed, shellSingleQuote(dir)+"/*")
	}
	for _, app := range withReal(AgyAppDir()) {
		allowed = append(allowed, shellSingleQuote(app+"/brain/")+`"$c"/.system_generated/steps/*/output.txt`)
	}
	return `c=$(printf '%s' "$in" | ` + ownConversation + `); case "$c" in ''|*[!0-9a-f-]*) c=none;; esac; ` +
		`p=$(tr '\n' ' ' | grep -iEo '"(absolute)?path"[[:space:]]*:[[:space:]]*"[^"]*"') || p=; ` +
		`case "$p" in *'` + "\n" + `'*) p=;; esac; p=${p#*:}; p=${p#*\"}; p=${p%\"}; ` +
		`case "$p" in file:///*%*) ;; file:///*) p=${p#file://};; esac; ` + // as agy names a saved result
		`case "$p" in ''|*\\*|*..*|*:*|'~'*) ` + deny + `;; ` +
		strings.Join(allowed, "|") + `) ;; *) ` + deny + `;; esac`
}

// writeBuiltinToolHook writes the hook for a session. With inputLog, each input
// the hook gets is added to that file first.
func writeBuiltinToolHook(workdir, server, inputLog string) error {
	allowed := []string{workdir}
	if server != "" {
		allowed = append(allowed, filepath.Join(AgyAppDir(), "mcp", server))
	}
	var dirs []string
	for _, dir := range allowed {
		dirs = append(dirs, withReal(dir)...)
	}
	command := toolHook(server, dirs)
	if inputLog != "" {
		command = `in=$(cat); printf '%s\n' "$in" >> ` + shellSingleQuote(inputLog) + `; printf '%s' "$in" | { ` + command + `; }`
	}
	data, err := json.MarshalIndent(map[string]any{"goclaw": map[string]any{"PreToolUse": []any{
		map[string]any{"matcher": ".*", "hooks": []any{map[string]any{"command": command, "timeout": 10}}},
	}}}, "", "  ")
	if err != nil {
		return err
	}
	return replaceFile(filepath.Join(workdir, ".agents", "hooks.json"), data)
}
