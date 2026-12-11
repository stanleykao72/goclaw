package providers

import (
	"sync"
)

// grokCLIMaxContextWindow is the advertised default context window for grok-4.5.
const grokCLIMaxContextWindow = 256_000

// GrokCLIProvider implements Provider by shelling out to the `grok` CLI binary
// (the Grok Build CLI shipped in cmux.app). It acts as a thin proxy, mirroring
// ClaudeCLIProvider: the CLI manages session history, tool execution, and
// context; GoClaw only forwards the latest user message and streams back text +
// thinking. Turns route through the user's grok.com subscription (no xAI API
// key), which makes it distinct from the OpenAI-compatible `xai` HTTP provider.
type GrokCLIProvider struct {
	name         string     // provider name (default: "grok-cli")
	cliPath      string     // path to grok binary (default: "grok")
	defaultModel string     // default: "grok-4.5"
	baseWorkDir  string     // base dir for agent workspaces (used as --cwd)
	permMode     string     // permission mode (default: "bypassPermissions")
	systemPrompt string     // optional system prompt injected via --rules when a request carries none
	envAllow     []string   // extra environment keys passed to the subprocess on top of grokEnvAllow (default: none)
	disallowed   string     // --disallowed-tools value (comma-separated; default: not passed)
	toolsAllow   string     // --tools value (comma-separated allow-list; default: not passed)
	sandbox      string     // --sandbox profile (default: not passed)
	allowSub     bool       // true = do not pass --no-subagents (default false: subagents disabled)
	mu           sync.Mutex // protects workdir creation
	sessionMu    sync.Map   // key: string, value: *sync.Mutex — per-session lock
}

// GrokCLIOption configures the provider.
type GrokCLIOption func(*GrokCLIProvider)

// WithGrokCLIName overrides the provider name (default: "grok-cli").
func WithGrokCLIName(name string) GrokCLIOption {
	return func(p *GrokCLIProvider) {
		if name != "" {
			p.name = name
		}
	}
}

// WithGrokCLIModel sets the default model alias (default: "grok-4.5").
func WithGrokCLIModel(model string) GrokCLIOption {
	return func(p *GrokCLIProvider) {
		if model != "" {
			p.defaultModel = model
		}
	}
}

// WithGrokCLIWorkDir sets the base work directory (passed to the CLI as --cwd).
func WithGrokCLIWorkDir(dir string) GrokCLIOption {
	return func(p *GrokCLIProvider) {
		if dir != "" {
			p.baseWorkDir = dir
		}
	}
}

// WithGrokCLIPermMode sets the permission mode (default: "bypassPermissions").
func WithGrokCLIPermMode(mode string) GrokCLIOption {
	return func(p *GrokCLIProvider) {
		if mode != "" {
			p.permMode = mode
		}
	}
}

// WithGrokCLISystemPrompt sets a fallback system prompt injected via the grok
// CLI's first-class `--rules` flag (appends to grok's built-in system prompt).
// It is used only when a request's messages carry no system message of their
// own; a per-request system message always takes precedence.
func WithGrokCLISystemPrompt(prompt string) GrokCLIOption {
	return func(p *GrokCLIProvider) {
		p.systemPrompt = prompt
	}
}

// WithGrokCLIEnvAllow adds environment keys (exact names, or a prefix with a
// trailing *) to the allow-list of variables passed to the grok subprocess.
// Default: none beyond grokEnvAllow. GROK* is never passed.
func WithGrokCLIEnvAllow(keys []string) GrokCLIOption {
	return func(p *GrokCLIProvider) { p.envAllow = append([]string(nil), keys...) }
}

// WithGrokCLIDisallowedTools sets the --disallowed-tools value (comma-separated
// built-in tool names). Empty (default) passes no such flag.
func WithGrokCLIDisallowedTools(tools string) GrokCLIOption {
	return func(p *GrokCLIProvider) { p.disallowed = tools }
}

// WithGrokCLIToolsAllow sets the --tools value (comma-separated allow-list of
// built-in tools). Empty (default) passes no such flag.
func WithGrokCLIToolsAllow(tools string) GrokCLIOption {
	return func(p *GrokCLIProvider) { p.toolsAllow = tools }
}

// WithGrokCLISandbox sets the --sandbox profile. Empty (default) passes no flag.
func WithGrokCLISandbox(profile string) GrokCLIOption {
	return func(p *GrokCLIProvider) { p.sandbox = profile }
}

// WithGrokCLIAllowSubagents lets grok spawn subagents. By default
// --no-subagents is passed: subagents inherit the permission mode, so they widen
// what a single prompt can do.
func WithGrokCLIAllowSubagents(allow bool) GrokCLIOption {
	return func(p *GrokCLIProvider) { p.allowSub = allow }
}

// extraArgs returns the isolation flags configured on the provider:
// --no-subagents unless allowed, plus the optional tool and sandbox flags, which
// are empty by default.
func (p *GrokCLIProvider) extraArgs() []string {
	var args []string
	if !p.allowSub {
		args = append(args, "--no-subagents")
	}
	if p.disallowed != "" {
		args = append(args, "--disallowed-tools", p.disallowed)
	}
	if p.toolsAllow != "" {
		args = append(args, "--tools", p.toolsAllow)
	}
	if p.sandbox != "" {
		args = append(args, "--sandbox", p.sandbox)
	}
	return args
}

// NewGrokCLIProvider creates a provider that invokes the grok CLI.
func NewGrokCLIProvider(cliPath string, opts ...GrokCLIOption) *GrokCLIProvider {
	if cliPath == "" {
		cliPath = "grok"
	}
	p := &GrokCLIProvider{
		name:         "grok-cli",
		cliPath:      cliPath,
		defaultModel: "grok-4.5",
		baseWorkDir:  defaultCLIWorkDir(),
		permMode:     "bypassPermissions",
		// sessionMu is zero-value ready (sync.Map)
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

func (p *GrokCLIProvider) Name() string         { return p.name }
func (p *GrokCLIProvider) DefaultModel() string { return p.defaultModel }

// Capabilities implements CapabilitiesAware for pipeline code-path selection.
// GrokCLI is subprocess-based — no HTTP adapter, capabilities only. Vision is
// false: the image stdin path is intentionally not implemented for this pass.
func (p *GrokCLIProvider) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Streaming:        true,
		ToolCalling:      true,
		StreamWithTools:  true,
		Thinking:         true,
		Vision:           false,
		CacheControl:     false,
		MaxContextWindow: grokCLIMaxContextWindow,
		TokenizerID:      "o200k_base",
	}
}

// Close implements io.Closer. GrokCLI holds no per-session temp files to clean
// up (no MCP config dirs, no generated settings), so this is a no-op today; the
// method exists to satisfy the same interface as ClaudeCLIProvider.
func (p *GrokCLIProvider) Close() error { return nil }

// lockSession acquires a per-session mutex to prevent concurrent CLI calls on
// the same session (grok stores sessions per-uuid and rejects concurrent use).
func (p *GrokCLIProvider) lockSession(sessionKey string) func() {
	actual, _ := p.sessionMu.LoadOrStore(sessionKey, &sync.Mutex{})
	m := actual.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}
