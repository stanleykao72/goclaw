package agycli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nextlevelbuilder/goclaw/internal/hostpaths"
)

// session_interactive.go implements the PERSISTENT interactive agy session — the
// only path that gives true multi-turn memory.
//
// Phase 0 (agy v1.0.10) established that "agy --print" CANNOT resume: every call
// is a fresh conversation and --conversation/-c do not replay prior context. So
// the only way to keep memory across turns is to hold ONE live interactive agy
// process open and feed it multiple prompts. That is exactly what Session does:
// it launches agy (NO --print) inside a tmux session and drives it with
// send-keys / capture-pane.
//
// Turn detection (Phase 0 Q3, verified against real agy v1.0.10):
//   - READY / awaiting input  <=>  pane contains "? for shortcuts"
//     AND does NOT contain "esc to cancel".
//   - BUSY / streaming         <=>  pane contains "esc to cancel".
//   - The bare ">" input glyph appears in BOTH states — never use it.
//   - Require 2 consecutive idle reads (stability) to dodge a sub-second idle
//     blip that happens between tool steps.
//   - First-run TRUST GATE: a fresh/untrusted workspace shows
//     "Do you trust the contents of this project?" BEFORE the TUI. It has NEITHER
//     marker. Detect ("trust" / "Do you trust") and send Enter once to accept,
//     then await ready.

// Turn-detection anchors. These are substrings of the rendered pane footer.
const (
	// readyMarker is present in the footer ONLY when agy is idle / awaiting input.
	readyMarker = "? for shortcuts"
	// busyMarker is present in the footer ONLY while agy is streaming / running a
	// tool. It is mutually exclusive with the ready state per Phase 0 Q3.
	busyMarker = "esc to cancel"
)

// trustMarkers are substrings that identify the first-run "Do you trust the
// contents of this project?" gate. The gate carries neither readyMarker nor
// busyMarker, so without this detection it would look like a perpetual
// not-ready screen.
// The word alone is not enough: a directory on screen may be named after it.
var trustMarkers = []string{"Do you trust", "trust the contents", "Trust this folder?"}

// Session defaults.
const (
	defaultPaneWidth    = 200
	defaultPaneHeight   = 50
	defaultReadyTimeout = 60 * time.Second
	// sessionPollInterval is how often we re-capture the pane while waiting for a
	// turn to finish. ~600ms per Phase 3 guidance: responsive but not hammering.
	sessionPollInterval = 600 * time.Millisecond
)

// geminiInstructionsFile is the per-workspace context file agy (Gemini CLI
// lineage) auto-reads as system/context instructions. agy FOLLOWS its contents
// and does NOT echo them back, unlike text folded into the --print prompt. We
// write the system prompt here before launch so it acts as a true system prompt.
const geminiInstructionsFile = "GEMINI.md"

// agyChannelDirective is always appended to GEMINI.md. agy is agentic and will
// otherwise render INTERACTIVE choice menus (arrow-key selectors) that a
// text-only messaging channel (e.g. LINE WORKS) cannot operate — the turn then
// hangs waiting for a key press that never comes. This directive tells agy the
// channel is text-only so it answers in plain text instead. Verified on real agy
// v1.0.10: with this directive agy stopped emitting the menu and replied in text.
const agyChannelDirective = "\n\n# Channel constraints (text-only)\n" +
	"You are operating on a TEXT-ONLY messaging channel. The user can only read " +
	"and type text — they CANNOT use arrow keys, menus, or interactive selectors. " +
	"NEVER present interactive choice menus, numbered selectors, or multiple-choice " +
	"prompts. If you need clarification, ask in plain text in ONE short sentence, or " +
	"make a reasonable assumption and answer directly. ALWAYS produce a final text " +
	"answer in your reply.\n\n" +
	"# No narration\n" +
	"Do NOT narrate your plan or your tool usage. Do NOT write sentences like " +
	"\"I will use the X tool\", \"I will read the schema of …\", \"I will list the " +
	"schemas …\", or \"I will now …\". Use tools silently and reply ONLY with the " +
	"final answer to the user's request — nothing else."

// SessionOptions configures a persistent interactive agy session.
type SessionOptions struct {
	Workdir         string        // cwd for the agy process (agy needs an active workspace)
	Model           string        // optional; passed as --model at launch when set
	SystemPrompt    string        // written to <Workdir>/GEMINI.md before launch so agy reads it as system/context instructions; NOT sent as a turn
	SkipPermissions bool          // --dangerously-skip-permissions at launch
	Sandbox         bool          // --sandbox at launch
	PaneWidth       int           // tmux pane width; default defaultPaneWidth (200)
	PaneHeight      int           // tmux pane height; default defaultPaneHeight (50)
	ReadyTimeout    time.Duration // wait for the initial prompt-ready; default 60s
	TurnTimeout     time.Duration // per-turn wait; default DefaultRunTimeout (5m)
	ScreenOnly      bool          // set when Workdir is shared, so agy's transcript cannot be attributed to this session
	BridgeServer    string        // name of this session's goclaw bridge, "" without one: agy is to use its tools, not its own command and file tools
	BridgeDenied    []string      // bridge tools agy may not use, besides BridgeToolsDenied
	HookInputLog    string        // file the hook adds each of its inputs to; only for the opt-in check against a real agy
}

// TurnResult is the outcome of one prompt/slash turn.
type TurnResult struct {
	Answer     string     // extracted + cleaned answer text for THIS turn
	RawCapture string     // full rendered pane capture (debug aid)
	Confidence Confidence // high = cleanly bounded between echo and footer; medium otherwise
	// HiddenPaths are the host paths taken out of Answer.
	HiddenPaths []string
	TimedOut    bool // true when the turn did not reach ready before TurnTimeout/ctx
	Blocked     bool // ended early because agy kept asking for permission; TimedOut is set too
	// Unfinished: agy may still act on this turn, so it is not to be given
	// another one.
	Unfinished bool
}

// Session is a persistent interactive agy process driven over tmux. It is safe
// for sequential use; SendPrompt/SendSlash are serialized by an internal mutex so
// overlapping turns cannot interleave send-keys/capture.
type Session struct {
	name   string // tmux session name
	binary string // resolved agy binary path
	opts   SessionOptions

	// conversation is the transcript this session was first matched to.
	conversation string

	foreground foreground // when agy was ready

	mu     sync.Mutex
	closed bool
}

// NewSession launches a persistent interactive agy process inside a fresh tmux
// session, accepts the first-run trust gate if present, waits for the initial
// prompt-ready, and returns a ready-to-drive Session. On any failure the tmux
// session is torn down before returning the error.
func NewSession(ctx context.Context, binary string, opts SessionOptions) (*Session, error) {
	if binary == "" {
		return nil, errors.New("agycli: NewSession: empty binary path")
	}
	if !tmuxAvailable() {
		return nil, ErrTmuxNotFound
	}

	opts = applySessionDefaults(opts)

	// Sync <Workdir>/GEMINI.md BEFORE launch so agy reads the system prompt as
	// system/context instructions (it follows them and does NOT echo them, the
	// way folding the system prompt into the --print/turn prompt would). The
	// workdir is stable per session_key and reused across restarts, so we must
	// ALSO clear a stale GEMINI.md when this session has no system prompt —
	// otherwise a previous run's instructions would silently survive. A failure
	// here is logged but non-fatal: the session can still run without it.
	// The rules and the hook are what keeps agy's own tools off the host: without
	// them it is not started.
	settings := ""
	if opts.Workdir != "" {
		syncGeminiInstructions(opts.Workdir, sessionInstructions(opts))
		if err := writeBuiltinToolHook(opts.Workdir, opts.BridgeServer, opts.HookInputLog); err != nil {
			return nil, fmt.Errorf("agycli: cannot write the tool hook: %w", err)
		}
		var err error
		if settings, err = writeSessionSettings(opts.Workdir, opts.BridgeServer, opts.BridgeDenied); err != nil {
			return nil, err
		}
	}

	name := uniqueSessionName()
	if err := newTmuxSession(name, opts.PaneWidth, opts.PaneHeight, opts.Workdir); err != nil {
		return nil, err
	}

	s := &Session{name: name, binary: binary, opts: opts}

	// Launch interactive agy (NO --print) in the pane. agy with no prompt opens
	// the TUI directly.
	cmdLine := buildInteractiveLaunch(binary, opts)
	if settings != "" {
		cmdLine += " --settings " + shellSingleQuote(settings)
	}
	if err := tmuxSendKeys(name, cmdLine, true); err != nil {
		s.Close()
		return nil, fmt.Errorf("agycli: launch agy: %w", err)
	}

	// Handle the trust gate (if any) and then await the initial ready footer.
	if err := s.awaitReady(ctx, opts.ReadyTimeout); err != nil {
		// Capture a final screen into the error for diagnosis before teardown.
		final, _ := tmuxCapturePane(name, 0, false)
		s.Close()
		if ctx.Err() == nil { // else it is the caller who gave up
			err = fmt.Errorf("%w: %w", ErrNotSent, err)
		}
		return nil, fmt.Errorf("agycli: agy never became ready: %w\n--- last pane ---\n%s", err, final)
	}

	s.foreground = foregroundOf(name)
	slog.Info("agycli: agy is ready", "command", s.foreground.command)
	return s, nil
}

// applySessionDefaults fills zero-valued options with their documented defaults.
func applySessionDefaults(o SessionOptions) SessionOptions {
	if o.PaneWidth <= 0 {
		o.PaneWidth = defaultPaneWidth
	}
	if o.PaneHeight <= 0 {
		o.PaneHeight = defaultPaneHeight
	}
	if o.ReadyTimeout <= 0 {
		o.ReadyTimeout = defaultReadyTimeout
	}
	if o.TurnTimeout <= 0 {
		o.TurnTimeout = DefaultRunTimeout
	}
	return o
}

// writeGeminiInstructions writes the system prompt to <workdir>/GEMINI.md so agy
// reads it as system/context instructions on launch. The workdir is created if
// needed (0700) and the file is written 0644 — it is agent instructions that agy
// must be able to read. Any failure is logged as a warning and swallowed: a
// missing context file degrades the session but must not abort it.
func syncGeminiInstructions(workdir, systemPrompt string) {
	// GEMINI.md ALWAYS carries at least the channel directive (text-only / no
	// interactive menus). With a system prompt we write systemPrompt + directive;
	// without one we write the directive alone (leading newlines stripped). Since
	// we always overwrite, a stale GEMINI.md from a previous run on this (stable,
	// reused) workdir is replaced — no separate removal needed.
	content := systemPrompt + agyChannelDirective
	if systemPrompt == "" {
		content = strings.TrimLeft(agyChannelDirective, "\n")
	}
	if err := os.MkdirAll(workdir, 0o700); err != nil {
		slog.Warn("agycli: failed to create workdir for GEMINI.md", "dir", workdir, "error", err)
		return
	}
	path := filepath.Join(workdir, geminiInstructionsFile)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		slog.Warn("agycli: failed to write GEMINI.md", "path", path, "error", err)
	}
}

// buildInteractiveLaunch assembles the shell line that starts interactive agy in
// the pane. It single-quotes the binary and each flag value so a model name with
// odd characters survives. No --print is ever passed (that would defeat the
// persistent session). Launch flags: --model, --dangerously-skip-permissions,
// --sandbox per opts.
func buildInteractiveLaunch(binary string, opts SessionOptions) string {
	var sb strings.Builder
	// exec: no shell is left to take what is typed once agy has ended.
	sb.WriteString("exec ")
	sb.WriteString(shellSingleQuote(binary))
	if opts.SkipPermissions {
		sb.WriteString(" --dangerously-skip-permissions")
	}
	if opts.Sandbox {
		sb.WriteString(" --sandbox")
	}
	if opts.Model != "" {
		sb.WriteString(" --model ")
		sb.WriteString(shellSingleQuote(opts.Model))
	}
	return sb.String()
}

// ErrNotSent reports that a prompt was not submitted: agy has ended, or shows
// something that does not take a message. Sending it to a new session is safe.
var ErrNotSent = errors.New("agycli: prompt not sent")

// inputWait is how long SendPrompt waits for agy to take input; Escape is
// pressed once at half of it.
var inputWait = 10 * time.Second

// SendPrompt types text into the live agy process, waits for the turn to
// complete, and returns this turn's extracted answer.
func (s *Session) SendPrompt(ctx context.Context, text string) (TurnResult, error) {
	return s.sendAndAwait(ctx, asMessage(text))
}

var (
	mention = regexp.MustCompile(`\S*@\S*`)
	// email is the only text in which @ is no file reference to agy.
	email = regexp.MustCompile(`^[^A-Za-z0-9@]*[A-Za-z0-9][A-Za-z0-9._%+-]*@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+([^A-Za-z0-9@/\\~.-].*|\.)?$`)
	// commandLine is a line agy would take for a command if it came by itself;
	// \p{Cf} are the characters without width.
	commandLine = regexp.MustCompile(`^[\s\p{Z}\p{Cf}]*[!/@！／＠]`)
)

// asMessage makes text a plain message to agy, whose input line gives a meaning
// of its own to a first character such as / or !, to @ before a file name, and
// to control characters. An e-mail address stays as it is.
func asMessage(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t' || r == '\r':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, text)
	text = mention.ReplaceAllStringFunc(text, func(word string) string {
		if email.MatchString(word) && strings.Count(word, "@") == 1 {
			return word
		}
		return strings.TrimSuffix(strings.ReplaceAll(word, "@", "@ "), " ") // a last @ has nothing behind it
	})
	first, _ := utf8.DecodeRuneInString(strings.TrimSpace(text))
	if strings.TrimSpace(text) != "" && !unicode.IsLetter(first) && !unicode.IsDigit(first) {
		text = "Message: " + strings.TrimSpace(text)
	}
	// Further lines are part of one paste, unless agy has not asked for bracketed
	// paste: then each is submitted by itself. > has no meaning to agy.
	lines := strings.Split(text, "\n")
	for i := 1; i < len(lines); i++ {
		if commandLine.MatchString(lines[i]) {
			lines[i] = "> " + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

// SendSlash sends a slash command (e.g. "/clear", "/model gemini-3-pro"). Some
// slash commands don't produce a normal answer block; the Answer is then empty.
// SendSlash does not hang waiting for an answer (it still waits for the
// footer to return to ready, bounded by TurnTimeout).
func (s *Session) SendSlash(ctx context.Context, cmd string) (TurnResult, error) {
	return s.sendAndAwait(ctx, cmd)
}

// sendAndAwait is the shared core of SendPrompt/SendSlash: snapshot, type+enter,
// await turn, extract.
func (s *Session) sendAndAwait(ctx context.Context, text string) (TurnResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return TurnResult{}, fmt.Errorf("%w: session is closed", ErrNotSent)
	}

	guard := &permissionGuard{session: s}
	if err := guard.clearWaiting(ctx); err != nil {
		return TurnResult{}, err
	}
	deadline := time.Now().Add(s.opts.TurnTimeout)
	guard.message = unspaced(text)

	res, err := s.ask(ctx, text, deadline, guard)
	// agy stops at a refusal instead of looking for another way: tell it to.
	if err == nil && guard.refused > 0 && res.Answer == "" && !res.TimedOut && !s.opts.ScreenOnly {
		slog.Info("agycli: no answer after a refusal, asking agy to go on another way")
		res, err = s.ask(ctx, s.continueText(), deadline, guard)
		if errors.Is(err, ErrNotSent) {
			// The user's message was: it must not be sent again.
			return TurnResult{TimedOut: true}, nil
		}
	}
	return res, err
}

func (s *Session) continueText() string {
	if s.opts.BridgeServer == "" {
		return continueAfterRefusal
	}
	return strings.ReplaceAll(continueAfterRefusal, "goclaw-bridge", s.opts.BridgeServer)
}

// ask sends one message and collects its answer.
func (s *Session) ask(ctx context.Context, text string, deadline time.Time, guard *permissionGuard) (TurnResult, error) {
	start := time.Now()
	refusedBefore := guard.refused

	if err := s.awaitInput(ctx); err != nil {
		return TurnResult{}, err
	}
	BeforeSend(ctx)
	if err := tmuxSendKeys(s.name, text, false); err != nil {
		return TurnResult{}, fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	if err := tmuxSendKeys(s.name, "", true); err != nil {
		return TurnResult{}, fmt.Errorf("agycli: send prompt: %w", err)
	}

	turnErr := s.awaitTurn(ctx, time.Until(deadline), guard)
	timedOut := turnErr != nil

	raw, capErr := tmuxCapturePane(s.name, 0, false)
	if capErr != nil {
		slog.Warn("agycli: no screen after the turn", "error", capErr)
		timedOut = timedOut || s.opts.ScreenOnly
	}

	answer, conf, unfinished := "", ConfidenceLow, false
	switch {
	case guard.blocked: // already logged
	case errors.Is(turnErr, errEnded) && !s.opts.ScreenOnly:
		// It may have finished first: then the answer is in the transcript.
		answer, s.conversation = finishedAnswer(s.opts.Workdir, text, start, s.conversation)
		if timedOut = s.conversation == ""; !timedOut {
			conf = ConfidenceHigh
		}
		unfinished = true
		slog.Warn("agycli: agy ended during the turn", "answered", !timedOut)
	case timedOut:
		// A half-drawn screen holds narration and tool output. The turn may
		// still be running, so the caller must not reuse this session.
		slog.Warn("agycli: turn timed out, no answer taken")
	case s.opts.ScreenOnly:
		// A call without a session: nobody reads this as a chat reply.
		answer, conf = extractTurnAnswer(raw, text)
		slog.Info("agycli: answer read from the screen", "confidence", conf, "empty", answer == "")
	default:
		// What a user is sent comes from the transcript only: the screen mixes
		// the answer with tool output.
		waitCtx, stop := context.WithCancel(ctx)
		working := func() bool {
			prompting := guard.check()
			if guard.blocked {
				stop()
			}
			return prompting || s.working()
		}
		var id string
		answer, id = awaitTranscriptAnswer(waitCtx, s.opts.Workdir, text, start, s.conversation,
			deadline, working, func() bool { return guard.refused > refusedBefore })
		stop()
		// Given up on a turn that may still be running: not to be reused.
		timedOut = guard.blocked || ctx.Err() != nil || id == "" && s.working()
		if id != "" {
			conf = ConfidenceHigh
		}
		// An answer whose last step still asks for a tool, or a screen that
		// takes no message: agy may yet act on this turn.
		if !timedOut && id != "" {
			_, _, _, stage := lookup(s.opts.Workdir, text, start, id, false)
			unfinished = stage != "" || s.working()
		}
		// Not found: look for the conversation afresh next time.
		s.conversation = id
	}
	shown, hidden := hostpaths.HideRefs(answer, []string{s.opts.Workdir, AgyAppDir()})
	return TurnResult{
		Answer:      shown,
		HiddenPaths: hidden,
		RawCapture:  raw,
		Confidence:  conf,
		TimedOut:    timedOut,
		Blocked:     guard.blocked,
		Unfinished:  unfinished,
	}, nil
}

// awaitInput returns once agy takes a message. A screen that does not is sent
// one Escape, never Enter: it may be a question whose default answer is yes.
func (s *Session) awaitInput(ctx context.Context) error {
	start, escaped := time.Now(), false
	for {
		raw, err := tmuxCapturePane(s.name, 0, false)
		if err != nil && !tmuxHasSession(s.name) {
			return fmt.Errorf("%w: %w", ErrNotSent, errEnded)
		}
		if now := foregroundOf(s.name); now.shellInsteadOf(s.foreground) {
			slog.Warn("agycli: a shell has taken agy's place, message not sent",
				"command", now.command, "at_start", s.foreground.command, "bottom", screenShape(raw, 6))
			return fmt.Errorf("%w: %w", ErrNotSent, errEnded)
		}
		screen := string(StripANSI([]byte(raw)))
		if err == nil && takesInput(screen) {
			return nil
		}
		waited := time.Since(start)
		if waited > inputWait {
			slog.Warn("agycli: agy does not take input, message not sent",
				"command", foregroundOf(s.name).command, "at_start", s.foreground.command, "bottom", screenShape(screen, 6))
			return fmt.Errorf("%w: agy does not take input", ErrNotSent)
		}
		if !escaped && waited > inputWait/2 {
			escaped = true
			slog.Warn("agycli: agy does not take input, pressing Escape")
			_ = tmuxSendKey(s.name, "Escape")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sessionPollInterval / 2):
		}
	}
}

// takesInput reports whether the bottom of the screen is agy's idle footer. Text
// further up does not count: it may be quoted from anywhere.
func takesInput(clean string) bool { return classifyState(bottomLines(clean)) == stateReady }

// bottomLines returns the last three lines that are not blank.
func bottomLines(clean string) string {
	var bottom []string
	lines := strings.Split(clean, "\n")
	for i := len(lines) - 1; i >= 0 && len(bottom) < 3; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			bottom = append(bottom, lines[i])
		}
	}
	return strings.Join(bottom, "\n")
}

// foreground is what has a pane's terminal: the command as tmux names it, and
// its process group, "" when ps does not tell.
type foreground struct{ command, group string }

func foregroundOf(session string) foreground {
	cmd, err := tmuxCmd("display-message", "-p", "-t", session, "#{pane_pid} #{pane_current_command}")
	if err != nil {
		return foreground{}
	}
	out, err := cmd.Output()
	pid, command, ok := strings.Cut(strings.TrimSpace(string(out)), " ")
	if err != nil || !ok {
		return foreground{}
	}
	group, _ := exec.Command("ps", "-o", "tpgid=", "-p", pid).Output()
	return foreground{command, strings.TrimSpace(string(group))}
}

var shells = []string{"sh", "bash", "zsh", "fish", "dash", "ash", "ksh", "mksh", "csh", "tcsh", "nu", "pwsh"}

// shellInsteadOf reports whether a shell has the terminal that agy had. exec
// leaves no shell behind agy, but one it was started from inside another remains.
// The name alone does not tell, as agy may be started by a script, nor does a
// change alone: what agy is called in tmux is not known for every installation.
func (f foreground) shellInsteadOf(atStart foreground) bool {
	return f != atStart && slices.Contains(shells, strings.TrimPrefix(f.command, "-"))
}

var (
	letters = regexp.MustCompile(`[\pL\pM]+`)
	digits  = regexp.MustCompile(`\pN+`)
	repeats = regexp.MustCompile(`\s+|─+|═+|━+`)
)

// screenShape describes the last n lines that are not blank without their words,
// to tell from a log why a screen was not recognised.
func screenShape(screen string, n int) string {
	var shape []string
	lines := strings.Split(screen, "\n")
	for i := len(lines) - 1; i >= 0 && len(shape) < n; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		l = digits.ReplaceAllString(letters.ReplaceAllString(l, "a"), "0")
		l = repeats.ReplaceAllStringFunc(l, func(r string) string { _, size := utf8.DecodeRuneInString(r); return r[:size] })
		if r := []rune(l); len(r) > 80 {
			l = string(r[:80])
		}
		shape = append([]string{l}, shape...)
	}
	return strings.Join(shape, " | ")
}

// working reports whether agy is doing anything but waiting for a message.
func (s *Session) working() bool {
	screen, err := tmuxCaptureScreen(s.name)
	return err == nil && !takesInput(screen)
}

// Capture returns the full rendered pane (full scrollback, no escapes).
func (s *Session) Capture() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", errors.New("agycli: session is closed")
	}
	return tmuxCapturePane(s.name, 0, false)
}

// Close terminates the tmux session (which reaps the agy process running as the
// pane's shell child). It is idempotent and safe to call twice.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	tmuxKillSession(s.name)
	return nil
}

// Name returns the tmux session name (useful for tests asserting teardown).
func (s *Session) Name() string { return s.name }

// awaitReady polls the pane until it reaches the ready state, auto-accepting the
// trust gate once if it appears. Bounded by ctx and timeout. It enforces the
// 2-consecutive-idle stability rule.
//
// requireLeaveReady is false here: at boot the pane goes unknown/booting -> ready,
// it is never already-ready before we start, so there is no pre-turn ready frame
// to guard against.
func (s *Session) awaitReady(ctx context.Context, timeout time.Duration) error {
	return s.pollUntilReady(ctx, timeout, true, false, nil)
}

// awaitTurn polls the pane until the footer returns to the ready state after a
// prompt was sent, refusing permission prompts on the way, and enforces the
// 2-consecutive-idle rule. The trust gate is not looked for here: it belongs to
// startup, and accepting it presses Enter, which would approve a permission
// prompt that mentions trust.
// Returns a non-nil error on timeout/cancel (the caller maps it to TimedOut).
//
// requireLeaveReady is TRUE here: immediately after send-keys the pane is still
// showing the PREVIOUS turn's ready footer (agy has not yet rendered
// "esc to cancel"). Without a guard, two consecutive captures of that stale ready
// footer would be misread as "this turn already finished" — a false positive that
// silently extracts the previous turn's answer and breaks multi-turn memory. The
// guard makes the loop first observe a non-ready (busy / re-rendering) frame
// before any ready streak can count.
func (s *Session) awaitTurn(ctx context.Context, timeout time.Duration, guard *permissionGuard) error {
	return s.pollUntilReady(ctx, timeout, false, true, guard)
}

// pollUntilReady is the shared polling loop. It waits for two consecutive idle
// (ready) captures. While waiting it auto-accepts the trust gate at most once
// (when acceptTrust is true). A neither-marker screen that is NOT a trust gate is
// treated as still-initializing and keeps the loop going until the deadline.
//
// When requireLeaveReady is true the loop will NOT accept any ready streak until
// it has first seen at least one non-ready (busy or unknown) frame — this defeats
// the post-send race where the pre-turn ready footer is still on screen.
//
// guard, when set, refuses permission prompts; errPermissionBlocked is returned
// once it gives up.
func (s *Session) pollUntilReady(ctx context.Context, timeout time.Duration, acceptTrust, requireLeaveReady bool, guard *permissionGuard) error {
	deadline := time.Now().Add(timeout)
	pollCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	trustAccepted := false
	idleStreak := 0
	// leftReady tracks whether we have observed a non-ready frame yet. When
	// requireLeaveReady is false we treat the turn as already-left (true) so the
	// boot path is unaffected.
	leftReady := !requireLeaveReady
	var lastCapture string
	ended := false

	ticker := time.NewTicker(sessionPollInterval)
	defer ticker.Stop()

	check := func() (done bool) {
		if guard != nil && guard.check() {
			idleStreak = 0
			leftReady = true
			return guard.blocked
		}
		raw, err := tmuxCapturePane(s.name, 0, false)
		if err != nil {
			idleStreak = 0
			ended = !tmuxHasSession(s.name)
			return false
		}
		clean := string(StripANSI([]byte(raw)))

		// Trust gate: accept once, then keep polling for the TUI. A trust gate is
		// itself a non-ready frame, so seeing it satisfies the leave-ready guard.
		if acceptTrust && !trustAccepted && isTrustGate(clean) {
			_ = tmuxSendKeys(s.name, "", true) // Enter to accept (default Yes)
			trustAccepted = true
			idleStreak = 0
			leftReady = true
			return false
		}

		// Only the footer counts: a message or an answer may quote either marker.
		// A choice menu is the guard's to dismiss.
		switch takesInput(clean) {
		case true:
			// Post-send guard: ignore ready frames until the turn has actually
			// started (a non-ready frame seen). This is the stale pre-turn footer.
			if !leftReady {
				idleStreak = 0
				lastCapture = clean
				return false
			}
			// Stability: require 2 consecutive idle reads. To dodge a transient
			// blip we also accept byte-stability across the two reads.
			if idleStreak == 0 {
				idleStreak = 1
				lastCapture = clean
				return false
			}
			// Second consecutive ready read => stable.
			_ = lastCapture
			idleStreak = 2
			return true
		default: // busy or unknown
			idleStreak = 0
			leftReady = true
			lastCapture = clean
			return false
		}
	}

	// Immediate first check (don't wait a full tick before the first capture).
	finished := func() error {
		if guard != nil && guard.blocked {
			return errPermissionBlocked
		}
		return nil
	}
	if check() {
		return finished()
	}
	for !ended {
		select {
		case <-pollCtx.Done():
			return pollCtx.Err()
		case <-ticker.C:
			if check() {
				return finished()
			}
		}
	}
	return errEnded
}

var errPermissionBlocked = errors.New("agycli: agy keeps asking for permission")
var errEnded = errors.New("agy has ended")

// paneState classifies the rendered footer into the three Phase 0 Q3 states.
type paneState int

const (
	stateUnknown       paneState = iota // neither marker (trust gate / still booting)
	stateBusy                           // "esc to cancel" present
	stateReady                          // "? for shortcuts" present AND no busy marker
	stateAwaitingInput                  // interactive choice-menu shown; agy waits for a key the text channel can't send — treat as terminal
)

// awaitSelectHints are the selection/skip cues on the interactive menu footer.
// They are only honored on a line that ALSO carries the up-arrow glyph, so prose
// mentioning these words cannot misfire the menu detection.
var awaitSelectHints = []string{"Select", "Confirm", "Skip"}

// classifyState applies the Phase 0 Q3 rule to already-ANSI-stripped pane text.
// busy wins over ready when both substrings somehow co-occur in a transient
// frame (treat as still-busy to avoid a premature ready).
func classifyState(clean string) paneState {
	// Awaiting-input (interactive menu) is checked FIRST: the menu footer also
	// shows the busy marker ("esc to cancel"), so without this the menu would be
	// misread as busy and the turn would hang forever (the user can't press keys).
	if isAwaitingInput(clean) {
		return stateAwaitingInput
	}
	hasBusy := strings.Contains(clean, busyMarker)
	hasReady := strings.Contains(clean, readyMarker)
	switch {
	case hasBusy:
		return stateBusy
	case hasReady:
		return stateReady
	default:
		return stateUnknown
	}
}

// isAwaitingInput reports whether the pane shows agy's interactive choice menu
// (agy is blocked waiting for an arrow-key selection). The menu footer renders
// the up-arrow glyph and a select/skip cue on ONE line (after tmux -J rejoin),
// e.g. "↑/↓ Navigate · enter Select · esc Skip". Require both ON THE SAME LINE,
// anchored by the "↑" glyph — prose mentioning "Select"/"Navigate" across the
// pane (or a streaming fragment) cannot trigger it.
func isAwaitingInput(clean string) bool {
	for _, line := range strings.Split(clean, "\n") {
		if strings.Contains(line, "↑") && containsAny(line, awaitSelectHints) {
			return true
		}
	}
	return false
}

// containsAny reports whether s contains any of the given substrings.
func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// isTrustGate reports whether the (ANSI-stripped) pane shows the first-run trust
// prompt. It requires a trust marker AND the absence of both turn markers, so a
// normal answer that merely mentions the word "trust" is not misdetected.
func isTrustGate(clean string) bool {
	if strings.Contains(clean, busyMarker) || strings.Contains(clean, readyMarker) {
		return false
	}
	lower := strings.ToLower(clean)
	for _, m := range trustMarkers {
		if strings.Contains(lower, strings.ToLower(m)) {
			return true
		}
	}
	return false
}

// extractTurnAnswer pulls THIS turn's answer out of a full-scrollback capture,
// for calls without a session. It returns "" whenever it cannot tell the answer
// from other screen content: the turn must end at a footer, and nothing printed
// by a tool may lie between the last thought summary and that footer.
func extractTurnAnswer(raw, promptText string) (string, Confidence) {
	lines := screenLines(raw)
	echoes := promptEchoes(lines, promptText)
	if len(echoes) == 0 {
		return "", ConfidenceLow
	}
	lo := echoes[len(echoes)-1]
	hi := footerIndexAfter(lines, lo-1)
	if hi < 0 || !strings.Contains(lines[hi], readyMarker) {
		return "", ConfidenceLow
	}

	thought, tool := -1, -1
	for i := lo; i < hi; i++ {
		switch {
		case isThoughtSummary(lines[i]):
			thought = i
		case startsWithMarker(lines[i]):
			tool = i
		}
	}
	// A tool's output carries no marker of its own, so without a later thought
	// there is no telling where it ends.
	if tool > thought {
		return "", ConfidenceLow
	}
	if thought >= 0 {
		lo = thought
	}

	cleaned := cleanAnswerLines(lines[lo:hi])
	if strings.TrimSpace(cleaned) == "" {
		return "", ConfidenceLow
	}
	return cleaned, ConfidenceHigh
}

func screenLines(raw string) []string {
	return strings.Split(string(StripANSI([]byte(raw))), "\n")
}

// startsWithMarker reports whether a line opens with a status glyph at the left
// edge; answer text is indented.
func startsWithMarker(line string) bool {
	for _, g := range append([]string{"○", "⎿", "└"}, agenticGlyphs...) {
		if strings.HasPrefix(line, g) {
			return true
		}
	}
	return false
}

// isThoughtSummary matches "▸ Thought for 3s" and the expandable form marked
// "○", which is matched only here because answers may use it as a bullet.
func isThoughtSummary(line string) bool {
	t := strings.TrimPrefix(strings.TrimSpace(line), "○")
	return strings.HasPrefix(stripLeadingAgenticGlyphs(t), "Thought for ")
}

// The echo starts at the left edge, inside an input box border or not.
var echoLine = regexp.MustCompile(`^(?:[│|] ?)?>`)

// promptEchoes returns, for each echo of the whole prompt, the index of the
// line after it. A prompt that is multi-line or wrapped spans several lines,
// each of which must be exactly what comes next in the prompt.
func promptEchoes(lines []string, promptText string) []int {
	var after []int
	for i, l := range lines {
		if !echoLine.MatchString(l) {
			continue
		}
		rest := unspaced(promptText)
		first := unspaced(strings.TrimRight(stripPromptGlyph(l), "│ \t"))
		if first == "" || !strings.HasPrefix(rest, first) {
			continue
		}
		rest, next := rest[len(first):], i+1
		for j := next; j < len(lines) && rest != ""; j++ {
			line := unspaced(strings.TrimRight(stripPromptGlyph(lines[j]), "│ \t"))
			if line == "" {
				continue
			}
			if !strings.HasPrefix(rest, line) {
				break
			}
			rest, next = rest[len(line):], j+1
		}
		if rest == "" {
			after = append(after, next)
		}
	}
	return after
}

func unspaced(s string) string { return strings.Join(strings.Fields(s), "") }

// footerIndexAfter returns the index of the first footer/ready line at or after
// `after`+1, or -1 if none. A footer line is one containing the ready marker or
// the model label hint "(Medium)" / "Flash" / "Pro" style — but we anchor on the
// readyMarker primarily since it's the stable Phase 0 Q3 signal.
func footerIndexAfter(lines []string, after int) int {
	start := 0
	if after >= 0 {
		start = after + 1
	}
	for i := start; i < len(lines); i++ {
		if strings.Contains(lines[i], readyMarker) || strings.Contains(lines[i], busyMarker) {
			return i
		}
	}
	return -1
}

// stripPromptGlyph removes a leading ">" input glyph (and any box-drawing /
// padding around it) from a rendered line so the prompt text can be matched.
func stripPromptGlyph(line string) string {
	s := line
	// Drop common left box-drawing characters and the ">" glyph + spaces.
	s = strings.TrimLeft(s, "│|> \t")
	return s
}

// cleanAnswerLines turns a slice of rendered answer lines into clean text. It
// drops input-box borders, footer/marker lines, and a bare ">" prompt line, but
// PRESERVES internal blank lines so multi-line / multi-paragraph answers survive.
// Leading/trailing blank lines are trimmed.
func cleanAnswerLines(lines []string) string {
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimRight(lines[i], " \t")
		// The summary may carry a leading agentic glyph ("▸ Thought for 3s").
		if isThoughtSummary(trimmed) {
			// A wrapped reasoning summary runs on until its parenthesis closes.
			depth := strings.Count(trimmed, "(") - strings.Count(trimmed, ")")
			for depth > 0 && i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
				i++
				depth += strings.Count(lines[i], "(") - strings.Count(lines[i], ")")
			}
			if isThoughtTitle(lines, i+1) {
				i++
			}
			continue
		}
		if isChromeLine(trimmed) {
			continue
		}
		out = append(out, trimmed)
	}
	// Trim leading/trailing blank lines without collapsing internal ones.
	for len(out) > 0 && strings.TrimSpace(out[0]) == "" {
		out = out[1:]
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	// Remove the uniform left gutter agy renders in front of answer lines (a 2+
	// space indent) while PRESERVING relative indentation (e.g. nested list items
	// or code blocks). Done by stripping the longest common leading-whitespace
	// prefix shared by every non-blank line.
	out = dedent(out)
	return strings.Join(out, "\n")
}

// thoughtTitle matches a phrase of two or more English words, capitalised.
var thoughtTitle = regexp.MustCompile(`^[A-Z][A-Za-z'-]*( [A-Za-z'-]+)+$`)

// isThoughtTitle reports whether lines[i], directly under a "Thought for"
// summary, is the thought's title rather than the answer. agy often shows no
// title, so anything doubtful is kept: a leaked title is one extra line, a
// dropped answer is lost. A title must also have answer text after it.
func isThoughtTitle(lines []string, i int) bool {
	if i >= len(lines) {
		return false
	}
	t := strings.TrimSpace(lines[i])
	if len(t) > 80 || !thoughtTitle.MatchString(t) {
		return false
	}
	for _, later := range lines[i+1:] {
		if strings.TrimSpace(later) != "" && !isChromeLine(later) {
			return true
		}
	}
	return false
}

// dedent strips the longest leading run of space/tab characters common to every
// non-blank line. Blank lines are ignored when computing the prefix and are left
// empty. Relative indentation is preserved.
func dedent(lines []string) []string {
	common := -1 // -1 = unset
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		n := 0
		for n < len(ln) && (ln[n] == ' ' || ln[n] == '\t') {
			n++
		}
		if common == -1 || n < common {
			common = n
		}
		if common == 0 {
			break
		}
	}
	if common <= 0 {
		return lines
	}
	out := make([]string, len(lines))
	for i, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			out[i] = ""
			continue
		}
		out[i] = ln[common:]
	}
	return out
}

// isChromeLine reports whether a line is TUI chrome (input-box border, footer,
// bare prompt glyph) rather than answer content. Blank lines are NOT chrome (we
// keep them to preserve answer structure).
func isChromeLine(trimmed string) bool {
	t := strings.TrimSpace(trimmed)
	if t == "" {
		return false // keep blanks for multi-line answers
	}
	// Footer / turn markers.
	if strings.Contains(t, readyMarker) || strings.Contains(t, busyMarker) {
		return true
	}
	// agy agentic-progress chrome rendered in the live TUI (not part of the
	// answer): thought lines ("▸ Thought for 1s, 380 tokens"), tool-call status
	// lines ("● WebSearch(...)", "⏺ ...", "✦ ..."), and the "(ctrl+o to expand)"
	// hint. These start with a distinct status glyph; matching the leading glyph
	// (after trimming) avoids touching real answer prose, which never starts with
	// these symbols.
	if isAgenticProgressLine(t) {
		return true
	}
	// Box-drawing only line (input box top/bottom borders).
	if isBoxDrawingOnly(t) {
		return true
	}
	// A bare prompt line: just the ">" glyph (optionally inside a box).
	stripped := strings.TrimSpace(stripPromptGlyph(t))
	if stripped == "" {
		return true
	}
	return false
}

// agenticGlyphs are the leading symbols agy uses for live thought/tool-status
// lines in the interactive TUI. Answer prose never begins with these.
var agenticGlyphs = []string{"▸", "▾", "▿", "●", "⏺", "✦", "◆", "·"}

// stripLeadingAgenticGlyphs removes any leading agentic glyphs (and surrounding
// whitespace) so a "▸ Thought for 3s" line is recognized the same as a bare
// "Thought for 3s" summary. agy sometimes renders the thought summary with a
// glyph and sometimes without; callers that match the summary text must tolerate
// both forms.
func stripLeadingAgenticGlyphs(t string) string {
	t = strings.TrimSpace(t)
	for {
		changed := false
		for _, g := range agenticGlyphs {
			if strings.HasPrefix(t, g) {
				t = strings.TrimSpace(strings.TrimPrefix(t, g))
				changed = true
			}
		}
		if !changed {
			return t
		}
	}
}

// isAgenticProgressLine reports whether t is an agy thought/tool-status chrome
// line that should not appear in the extracted answer.
func isAgenticProgressLine(t string) bool {
	// The "(ctrl+o to expand)" / "(ctrl+r to expand)" hint that agy appends to
	// collapsed tool-call lines.
	if strings.Contains(t, "ctrl+o to expand") || strings.Contains(t, "ctrl+r to expand") {
		return true
	}
	for _, g := range agenticGlyphs {
		if strings.HasPrefix(t, g) {
			return true
		}
	}
	// "Thought for <n>s" summary line even if the glyph was stripped/wrapped.
	if strings.HasPrefix(t, "Thought for ") {
		return true
	}
	return false
}

// isBoxDrawingOnly reports whether t consists solely of box-drawing characters,
// dashes, and spaces — i.e. an input-box border row with no text.
func isBoxDrawingOnly(t string) bool {
	for _, r := range t {
		switch {
		case r == ' ' || r == '\t':
		case r == '-' || r == '_' || r == '=':
		case r >= 0x2500 && r <= 0x257F: // Unicode box drawing block
		case r == '+' || r == '|' || r == '>':
		default:
			return false
		}
	}
	return len(strings.TrimSpace(t)) > 0
}
