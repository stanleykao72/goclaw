package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/nextlevelbuilder/goclaw/internal/config"
)

// claudeProjectPathEncoder matches how the Claude CLI encodes a working-directory
// path into its ~/.claude/projects/<encoded> session-store directory name: every
// character that is NOT [a-zA-Z0-9] (path separators, ".", "_", ":", AND non-ASCII
// such as CJK channel names like "lineworks-主管群") is replaced with "-", one dash
// per character. A previous strings.NewReplacer that only handled "/ _ . :" matched
// for ASCII paths but diverged for non-ASCII session keys, so sessionFileExists
// returned false and buildArgs chose --session-id for an already-existing session,
// yielding "Session ID ... is already in use".
var claudeProjectPathEncoder = regexp.MustCompile(`[^a-zA-Z0-9]`)

// cliNativeToolGoclawEquivalent maps Claude CLI native built-in tool names to
// their GoClaw canonical registry equivalents. (Upstream allows a native tool
// when its equivalent is policy-allowed; e-smith blocks them all — see
// disallowedCLITools.)
var cliNativeToolGoclawEquivalent = map[string]string{
	"Bash":      "exec",
	"Edit":      "edit",
	"Write":     "write_file",
	"Read":      "read_file",
	"WebFetch":  "web_fetch",
	"WebSearch": "web_search",
}

// cliNativeToolsAlwaysBlocked lists Claude CLI native tools with no GoClaw
// policy equivalent. They are always disallowed so agent tool policy cannot
// be bypassed through them.
//
// TodoRead and NotebookRead were removed here: current Claude CLI releases
// (>= 2.x) no longer register them, and a deny rule naming an unknown tool
// makes the CLI print "Permission deny rule ... matches no known tool" on
// every invocation. Their write-side counterparts TodoWrite/NotebookEdit
// still exist in the CLI and remain blocked.
var cliNativeToolsAlwaysBlocked = []string{
	"Glob", "Grep", "TodoWrite", "NotebookEdit",
}

var unknownDisallowedToolRe = regexp.MustCompile(`Permission deny rule "([^"]+)" matches no known tool`)

// disallowedCLITools computes the --disallowedTools value for the Claude CLI
// subprocess. e-smith DEVIATION FROM UPSTREAM (controller ruling, design D7,
// spec "CLI built-in tools stay blocked"): upstream un-blocks a native tool when
// the agent policy allows its GoClaw equivalent; here EVERY native tool is
// blocked regardless of agent tool policy — tools are reachable only through the
// gateway bridge. allowedToolNames is accepted only to keep the upstream call
// sites unchanged and is deliberately ignored.
func disallowedCLITools(_ []string) []string {
	blocked := make([]string, 0, len(cliNativeToolGoclawEquivalent)+len(cliNativeToolsAlwaysBlocked))
	for native := range cliNativeToolGoclawEquivalent {
		blocked = append(blocked, native)
	}
	blocked = append(blocked, cliNativeToolsAlwaysBlocked...)
	slices.Sort(blocked)
	return blocked
}

// filterInvalidDisallowedTools removes deny rules that the local Claude CLI has
// already rejected as unknown. Claude Code occasionally changes native tool
// names; retrying without rejected names keeps the provider usable while still
// denying every rule the installed CLI recognizes.
func (p *ClaudeCLIProvider) filterInvalidDisallowedTools(tools []string) []string {
	if len(tools) == 0 {
		return tools
	}
	filtered := tools[:0]
	for _, tool := range tools {
		if _, invalid := p.invalidDisallowedToolNames.Load(tool); invalid {
			continue
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

// noteInvalidDisallowedTool records a Claude CLI deny rule rejected by the
// installed CLI. It returns true only the first time the tool is observed so
// callers can bound retries.
func (p *ClaudeCLIProvider) noteInvalidDisallowedTool(stderr string) (string, bool) {
	match := unknownDisallowedToolRe.FindStringSubmatch(stderr)
	if len(match) != 2 {
		return "", false
	}
	tool := match[1]
	if tool == "" {
		return "", false
	}
	// stderr is not a trusted channel (hook output, echoed content): the tools we
	// always block must stay blocked, whatever it claims. Only names outside the
	// fixed list may be dropped for being unknown to this CLI version.
	if slices.Contains(disallowedCLITools(nil), tool) {
		slog.Warn("claude-cli: ignoring request to drop a fixed disallowed tool", "tool", tool)
		return tool, false
	}
	if _, loaded := p.invalidDisallowedToolNames.LoadOrStore(tool, struct{}{}); loaded {
		return tool, false
	}
	return tool, true
}

// validCLIModels lists accepted model aliases for the Claude CLI.
var validCLIModels = map[string]bool{
	"sonnet": true, "opus": true, "haiku": true,
}

// validateCLIModel checks if a model alias is supported by the Claude CLI.
func validateCLIModel(model string) error {
	if !validCLIModels[model] {
		return fmt.Errorf("claude-cli: unsupported model %q (valid: sonnet, opus, haiku)", model)
	}
	return nil
}

// buildArgs constructs CLI arguments.
// mcpConfigPath is the resolved per-session MCP config file (may differ per call).
// effort is the reasoning effort level (low/medium/high); empty or "off" omits the flag.
// allowedToolNames is the agent's policy-filtered canonical GoClaw tool set for this
// turn; it drives which Claude CLI native built-in tools are permitted (see
// disallowedCLITools). nil means "no tools allowed" (fail closed).
func (p *ClaudeCLIProvider) buildArgs(model, workDir, mcpConfigPath string, cliSessionID uuid.UUID, outputFormat string, hasImages, disableTools bool, effort string, allowedToolNames []string) []string {
	args := []string{
		"-p",
		"--output-format", outputFormat,
		"--model", model,
		"--permission-mode", p.permMode,
		"--verbose",
	}

	if effort != "" && effort != "off" {
		effort = strings.ToLower(strings.TrimSpace(effort))
		if isAlphaOnly(effort) {
			args = append(args, "--effort", effort)
		} else {
			slog.Warn("claude-cli: invalid effort value, skipping --effort flag", "effort", effort)
		}
	}

	if mcpConfigPath != "" {
		args = append(args, "--mcp-config", mcpConfigPath)
	}

	// Session persistence: check if CLI session file exists on disk.
	// If exists → --resume (continue conversation). If not → --session-id (create new).
	// Session files live at ~/.claude/projects/<sanitized-workdir>/<uuid>.jsonl
	sid := cliSessionID.String()
	if sessionFileExists(workDir, cliSessionID) {
		args = append(args, "--resume", sid)
	} else {
		args = append(args, "--session-id", sid)
	}

	if hasImages {
		args = append(args, "--input-format", "stream-json")
	}

	// --disallowedTools is always computed, regardless of whether an MCP config
	// path was resolved. Every native CLI tool is blocked on every run (agent
	// policy does not re-enable them): the agent's tools are reached through the
	// bridge, where policy and sender checks apply. disallowedCLITools ignores
	// its argument for that reason. This must never be skipped — omitting it previously let the CLI
	// subprocess run with its full native toolset unrestricted whenever no MCP
	// config was resolved.
	var blockedTools []string
	if disableTools {
		blockedTools = disallowedCLITools(nil)
	} else {
		blockedTools = disallowedCLITools(allowedToolNames)
	}
	blockedTools = p.filterInvalidDisallowedTools(blockedTools)
	args = append(args, "--disallowedTools", strings.Join(blockedTools, ","))

	if p.hooksSettingsPath != "" {
		args = append(args, "--settings", p.hooksSettingsPath)
	}

	return args
}

// resolveMCPConfigPath writes a per-session MCP config with agent context and returns its path.
// sessionKey is signed into the bridge headers; cliKey (sessionKey plus any
// cap-fallback suffix) only names the config directory.
func (p *ClaudeCLIProvider) resolveMCPConfigPath(ctx context.Context, sessionKey, cliKey string, bc BridgeContext) string {
	if p.mcpConfigData == nil {
		return ""
	}
	path := p.mcpConfigData.writeMCPConfigInternal(ctx, sessionKey, cliKey, bc)
	if path != "" {
		p.mcpConfigDirs.Store(filepath.Dir(path), struct{}{})
	}
	return path
}

// ensureWorkDir creates and returns a stable work directory for the given session key.
func (p *ClaudeCLIProvider) ensureWorkDir(sessionKey string) string {
	// Sanitize session key for filesystem safety (path traversal, null bytes, length)
	safe := sanitizePathSegment(sessionKey)
	dir := filepath.Join(p.baseWorkDir, safe)

	p.mu.Lock()
	defer p.mu.Unlock()

	if err := os.MkdirAll(dir, 0755); err != nil {
		slog.Warn("claude-cli: failed to create workdir", "dir", dir, "error", err)
		return os.TempDir()
	}
	return dir
}

// writeClaudeMD writes the system prompt to CLAUDE.md in the work directory.
// CLI reads this file automatically on every run (including --resume).
// Skips write if content is unchanged to avoid unnecessary disk I/O.
func (p *ClaudeCLIProvider) writeClaudeMD(workDir, systemPrompt string) {
	path := filepath.Join(workDir, "CLAUDE.md")
	if existing, err := os.ReadFile(path); err == nil && string(existing) == systemPrompt {
		return
	}
	if err := os.WriteFile(path, []byte(systemPrompt), 0600); err != nil {
		slog.Warn("claude-cli: failed to write CLAUDE.md", "path", path, "error", err)
	}
}

// extractFromMessages splits the message array into the system prompt, the
// latest user message (+ its images), and priorTurns — the ordered non-system
// turns BEFORE that latest user message. priorTurns is empty for a fresh
// single-turn request. It is consumed by cold-subprocess seeding (k-2) to
// replay history the CLI .jsonl no longer has after a respawn; current callers
// discard it (`_`), keeping behavior byte-identical until that wiring lands.
func extractFromMessages(msgs []Message) (systemPrompt, userMsg string, images []ImageContent, priorTurns []Message) {
	// Find the last user message (its index bounds priorTurns).
	lastUserIdx := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			lastUserIdx = i
			userMsg = msgs[i].Content
			images = msgs[i].Images
			break
		}
	}
	// System prompt = last system message; priorTurns = ordered non-system
	// turns excluding the latest user message.
	for i, m := range msgs {
		if m.Role == "system" {
			systemPrompt = m.Content
			continue
		}
		if i == lastUserIdx {
			continue
		}
		priorTurns = append(priorTurns, m)
	}
	return
}

// extractStringOpt gets a string value from Options map by key.
func extractStringOpt(opts map[string]any, key string) string {
	if opts == nil {
		return ""
	}
	if v, ok := opts[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// extractBoolOpt gets a bool value from Options map by key.
func extractBoolOpt(opts map[string]any, key string) bool {
	if opts == nil {
		return false
	}
	if v, ok := opts[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

// extractStringSliceOpt gets a []string value from Options map by key.
// Returns nil if absent or of an unexpected type (fail closed: callers must
// treat nil as "no tools allowed", not "unrestricted").
func extractStringSliceOpt(opts map[string]any, key string) []string {
	if opts == nil {
		return nil
	}
	v, ok := opts[key]
	if !ok {
		return nil
	}
	names, ok := v.([]string)
	if !ok {
		return nil
	}
	return names
}

// bridgeContextFromOpts builds a BridgeContext from the Options map.
func bridgeContextFromOpts(opts map[string]any) BridgeContext {
	return BridgeContext{
		AgentID:          extractStringOpt(opts, OptAgentID),
		UserID:           extractStringOpt(opts, OptUserID),
		Channel:          extractStringOpt(opts, OptChannel),
		ChatID:           extractStringOpt(opts, OptChatID),
		PeerKind:         extractStringOpt(opts, OptPeerKind),
		Workspace:        extractStringOpt(opts, OptWorkspace),
		TenantID:         extractStringOpt(opts, OptTenantID),
		LocalKey:         extractStringOpt(opts, OptLocalKey),
		SenderID:         extractStringOpt(opts, OptSenderID),
		ChannelType:      extractStringOpt(opts, OptChannelType),
		DelegationID:     extractStringOpt(opts, OptDelegationID),
		DelegationInputs: extractStringOpt(opts, OptDelegationInputs),
	}
}

// defaultCLIWorkDir returns dataDir/cli-workspaces.
func defaultCLIWorkDir() string {
	return filepath.Join(config.ResolvedDataDirFromEnv(), "cli-workspaces")
}

// deriveSessionUUID creates a deterministic UUID v5 from a session key string.
func deriveSessionUUID(sessionKey string) uuid.UUID {
	if sessionKey == "" {
		return uuid.New() // fallback: random
	}
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(sessionKey))
}

// sessionFileExists checks if a Claude CLI session file exists for the given work directory.
// Claude CLI resolves symlinks (e.g. /var/folders → /private/var/folders on macOS)
// before encoding the path, so we must do the same.
func sessionFileExists(workDir string, sessionID uuid.UUID) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	// Resolve symlinks to match CLI's path encoding (macOS: /var → /private/var)
	resolved, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		resolved = workDir
	}
	// Claude CLI stores sessions at: ~/.claude/projects/<encoded-path>/<session-id>.jsonl
	// CLI replaces path separators, "_", ".", and ":" with "-" in the path encoding.
	// On Windows: C:\Users\foo → C--Users-foo (backslash + colon both become "-")
	// On macOS/Linux: /home/foo → -home-foo (forward slash becomes "-")
	encoded := claudeProjectPathEncoder.ReplaceAllString(resolved, "-")
	sessionFile := filepath.Join(home, ".claude", "projects", encoded, sessionID.String()+".jsonl")
	_, err = os.Stat(sessionFile)
	return err == nil
}

// buildStreamJSONInput creates stream-json stdin for multimodal input
// (images/documents + text). The content block type is chosen from MIME:
//   - application/pdf → "document" (Anthropic PDF support, Claude 3.5+)
//   - image/*         → "image"
//
// MIME types that fit neither are emitted as "image" for backwards
// compatibility; the upstream Anthropic API will reject them explicitly
// rather than silently misroute.
func buildStreamJSONInput(text string, images []ImageContent) *bytes.Reader {
	var contentBlocks []map[string]any

	for _, img := range images {
		blockType := "image"
		if img.MimeType == "application/pdf" {
			blockType = "document"
		}
		contentBlocks = append(contentBlocks, map[string]any{
			"type": blockType,
			"source": map[string]any{
				"type":       "base64",
				"media_type": img.MimeType,
				"data":       img.Data,
			},
		})
	}

	if text != "" {
		contentBlocks = append(contentBlocks, map[string]any{
			"type": "text",
			"text": text,
		})
	}

	msg := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": contentBlocks,
		},
	}

	data, _ := json.Marshal(msg)
	return bytes.NewReader(data)
}

// buildColdSeedPreamble renders the compacted prior conversation turns as a
// plain-text transcript to prepend to the current user message when seeding a
// COLD (respawned) CLI subprocess whose .jsonl history is absent. The loop
// already built+compacted the full history (extractFromMessages returns it as
// priorTurns); on a cold subprocess the CLI cannot --resume it, so without this
// the model loses all context (cat K respawn-amnesia).
//
// A text preamble (rather than a stream-json assistant-role transcript) is used
// deliberately: it is deterministic and cannot break the cold path, whereas the
// CLI's replay semantics for assistant-role stdin messages under
// `--print --input-format stream-json` are not verifiable without the binary.
// Callers gate this on sessionFileExists==false so it fires exactly once per
// (re)spawn; warm turns keep last-msg-only + --resume (no double-replay).
func buildColdSeedPreamble(priorTurns []Message) string {
	if len(priorTurns) == 0 {
		return ""
	}
	const header = "[Conversation so far in this session, replayed because the session was restarted. Use it as context; do not respond to it directly.]\n\n"
	const footer = "[End of replayed history. Now respond to the new message below.]\n\n"
	entries := make([]string, 0, len(priorTurns))
	for _, m := range priorTurns {
		var sb strings.Builder
		switch m.Role {
		case "user":
			sb.WriteString("User: ")
		case "assistant":
			sb.WriteString("Assistant: ")
		default:
			sb.WriteString(m.Role + ": ")
		}
		content := strings.TrimSpace(m.Content)
		if m.Role == "tool" {
			content = truncateChars(content, coldPreambleMaxToolResultChars)
		}
		sb.WriteString(content)
		// Name the tools an assistant turn called so the CLI knows what already
		// ran (their results follow as "tool:" lines). Names only: arguments can
		// be large and carry credential-like fields.
		if len(m.ToolCalls) > 0 {
			names := make([]string, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				names = append(names, tc.Name)
			}
			if strings.TrimSpace(m.Content) != "" {
				sb.WriteString(" ")
			}
			sb.WriteString("[called tools: " + strings.Join(names, ", ") + "]")
		}
		sb.WriteString("\n\n")
		entries = append(entries, sb.String())
	}

	total := charCount(header) + charCount(footer)
	for _, e := range entries {
		total += charCount(e)
	}
	if total <= coldPreambleMaxChars {
		return header + strings.Join(entries, "") + footer
	}

	// Over the limit: drop the oldest turns, keep the newest, and say so.
	budget := coldPreambleMaxChars - charCount(header) - charCount(coldPreambleOmittedLine) - charCount(footer)
	start := len(entries)
	used := 0
	for i := len(entries) - 1; i >= 0; i-- {
		n := charCount(entries[i])
		if used+n > budget {
			break
		}
		used += n
		start = i
	}
	kept := entries[start:]
	if len(kept) == 0 {
		// Even the newest turn alone is too long (a huge non-tool message):
		// keep its head so the bound still holds.
		kept = []string{truncateChars(entries[len(entries)-1], budget-charCount(coldPreambleTruncMark)-2) + "\n\n"}
	}
	return header + coldPreambleOmittedLine + strings.Join(kept, "") + footer
}

const (
	// coldPreambleMaxChars bounds the whole cold preamble. It travels through
	// argv, where a single string is capped at 128 KiB on Linux (MAX_ARG_STRLEN).
	coldPreambleMaxChars = 60000
	// coldPreambleMaxToolResultChars bounds one replayed tool result.
	coldPreambleMaxToolResultChars = 4000

	coldPreambleTruncMark   = "…[truncated]"
	coldPreambleOmittedLine = "[older turns omitted]\n\n"
)

func charCount(s string) int { return utf8.RuneCountInString(s) }

// truncateChars keeps the first max characters of s and marks the cut.
func truncateChars(s string, max int) string {
	if max < 0 {
		max = 0
	}
	if charCount(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + coldPreambleTruncMark
}

// ResetCLISession deletes the Claude CLI session file and CLAUDE.md for a given session key.
// Called on /reset to ensure the CLI starts fresh instead of --resume-ing poisoned history.
// Safe to call even if CLI provider is not in use (no-op if files don't exist).
func ResetCLISession(baseWorkDir, sessionKey string) {
	if baseWorkDir == "" {
		baseWorkDir = defaultCLIWorkDir()
	}
	resetOneCLISession(baseWorkDir, sessionKey)
	// Cap-fallback sessions (":capfb-YYYY-MM", see capFallbackSuffix and OptCLISessionSuffix) hold the
	// same conversation under their own CLI session; clear every month's.
	prefix := sanitizePathSegment(sessionKey + capFallbackMarker)
	entries, err := os.ReadDir(baseWorkDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		month, ok := strings.CutPrefix(e.Name(), prefix)
		if !e.IsDir() || !ok || !capFallbackMonthRe.MatchString(month) {
			continue
		}
		resetOneCLISession(baseWorkDir, sessionKey+capFallbackMarker+month)
	}
}

// resetOneCLISession removes one session's .jsonl and CLAUDE.md. It returns the
// first removal error other than "does not exist" (callers may ignore it).
func resetOneCLISession(baseWorkDir, sessionKey string) error {
	var firstErr error
	note := func(err error) {
		if err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	safe := sanitizePathSegment(sessionKey)
	workDir := filepath.Join(baseWorkDir, safe)
	sessionID := deriveSessionUUID(sessionKey)

	// Delete CLI session .jsonl file from ~/.claude/projects/
	home, err := os.UserHomeDir()
	if err == nil {
		resolved, err := filepath.EvalSymlinks(workDir)
		if err != nil {
			resolved = workDir
		}
		encoded := claudeProjectPathEncoder.ReplaceAllString(resolved, "-")
		sessionFile := filepath.Join(home, ".claude", "projects", encoded, sessionID.String()+".jsonl")
		rmErr := os.Remove(sessionFile)
		if rmErr == nil {
			slog.Info("claude-cli: deleted session file on /reset", "path", sessionFile)
		}
		note(rmErr)
	}

	// Delete CLAUDE.md from workdir so it regenerates fresh
	claudeMD := filepath.Join(workDir, "CLAUDE.md")
	mdErr := os.Remove(claudeMD)
	if mdErr == nil {
		slog.Info("claude-cli: deleted CLAUDE.md on /reset", "path", claudeMD)
	}
	note(mdErr)
	return firstErr
}

// ResetCapFallbackSession drops this provider's cap-fallback CLI session for
// sessionKey+suffix, so the next call is cold and replays the loop history. The
// fallback provider calls it when a turn is stopped mid-way by the usage cap.
func (p *ClaudeCLIProvider) ResetCapFallbackSession(sessionKey, suffix string) error {
	// Same lock the CLI calls take: a call still running on this cliKey would
	// rewrite the .jsonl when it ends and make the session warm again.
	unlock := p.lockSession(sessionKey + suffix)
	defer unlock()
	return resetOneCLISession(p.baseWorkDir, sessionKey+suffix)
}

// filterCLIEnv removes CLAUDE* env vars to prevent nested session conflicts.
// Behavioral tuning vars are whitelisted so they can be set system-wide
// and picked up by claude-cli subprocesses.
func filterCLIEnv(environ []string) []string {
	allowed := map[string]bool{
		"CLAUDE_CODE_OAUTH_TOKEN":               true, // auth
		"CLAUDE_CODE_EFFORT_LEVEL":              true, // behavioral tuning
		"CLAUDE_CODE_DISABLE_ADAPTIVE_THINKING": true, // behavioral tuning
	}
	var filtered []string
	for _, e := range environ {
		key := e
		if before, _, ok := strings.Cut(e, "="); ok {
			key = before
		}
		if strings.HasPrefix(key, "CLAUDE") && !allowed[key] {
			continue
		}
		filtered = append(filtered, e)
	}
	return filtered
}

// isAlphaOnly returns true if s is non-empty and contains only a-z characters.
func isAlphaOnly(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, c := range s {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// removeEnvKey returns a copy of environ with all entries for the given key removed.
func removeEnvKey(environ []string, key string) []string {
	result := make([]string, 0, len(environ))
	for _, e := range environ {
		if k, _, _ := strings.Cut(e, "="); k != key {
			result = append(result, e)
		}
	}
	return result
}
