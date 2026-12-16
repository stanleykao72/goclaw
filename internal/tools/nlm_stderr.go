package tools

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
)

// nlmStderrMaxLen caps how much nlm stderr is carried into an error message.
const nlmStderrMaxLen = 300

// nlmTruncatedMark stands where the middle of an over-long stderr was dropped.
const nlmTruncatedMark = "…(truncated)…"

var (
	// emailRe matches mailbox addresses (never logged in full).
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	// secretKVRe matches "key=value" / "key: value" for secret-looking keys,
	// including Google cookie names (SID, HSID, SAPISID, __Secure-*PSID...).
	// The key may itself be quoted (JSON), and the value may be a quoted string
	// (spaces allowed) or an unquoted run.
	secretKVRe = regexp.MustCompile(`(?i)(["']?)\b((?:__secure-)?[a-z0-9_\-]*(?:token|secret|password|passwd|api[_-]?key|apikey|cookie|authorization|sid|psid|psidts|sapisid|hsid|ssid|apisid)[a-z0-9_\-]*)\b(["']?)(\s*[=:]\s*)(?:bearer\s+)?("[^"]*"|'[^']*'|[^\s;,'"&]+)`)
	// atParamRe is the NotebookLM XSRF token parameter, only in its URL/form
	// shape (?at=… or &at=…, or at= at the very start), so ordinary English such
	// as "failed at: step" is left alone.
	atParamRe = regexp.MustCompile(`(?i)((?:^|[?&])at=)[^\s&;,'"]+`)
	// bearerRe matches "Bearer <token>" appearing without a key prefix.
	bearerRe = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._\-+/=]+`)
	// longTokenRe matches any long opaque token-looking run (>= 24 chars) that
	// contains no whitespace — catches raw cookies / OAuth tokens / API keys.
	longTokenRe = regexp.MustCompile(`[A-Za-z0-9._\-+/=]{24,}`)
)

// sanitizeNLMStderr makes nlm's stderr safe to put in an error / log line:
// redacts emails and anything cookie/token-like, collapses whitespace, and
// truncates to nlmStderrMaxLen, keeping both ends (the failure reason is
// usually printed last). Redaction runs BEFORE truncation so a secret cut in
// half is never emitted.
func sanitizeNLMStderr(b []byte) string {
	s := string(b)
	s = bearerRe.ReplaceAllString(s, "[REDACTED]")
	s = secretKVRe.ReplaceAllString(s, "${1}${2}${3}${4}[REDACTED]")
	s = atParamRe.ReplaceAllString(s, "${1}[REDACTED]")
	s = emailRe.ReplaceAllString(s, "[EMAIL]")
	s = longTokenRe.ReplaceAllString(s, "[REDACTED]")
	s = strings.Join(strings.Fields(s), " ")
	// Truncate by rune: a byte cut can split a multibyte character.
	if r := []rune(s); len(r) > nlmStderrMaxLen {
		head := nlmStderrMaxLen / 2
		s = string(r[:head]) + nlmTruncatedMark + string(r[len(r)-(nlmStderrMaxLen-head):])
	}
	return s
}

// nlmFailure builds the error for a failed nlm run from both output streams:
// nlm prints its own errors on stdout, other failures land on stderr. Each
// stream is sanitized before it is carried, and the login is judged on the
// whole text of both, since truncation may drop the line.
func nlmFailure(err error, stderr, stdout []byte) error {
	wrapped := err
	if s := sanitizeNLMStderr(stderr); s != "" {
		wrapped = fmt.Errorf("%w: %s", wrapped, s)
	}
	if s := sanitizeNLMStderr(stdout); s != "" {
		wrapped = fmt.Errorf("%w: stdout: %s", wrapped, s)
	}
	if textSaysNLMAuth(string(stderr)) || textSaysNLMAuth(string(stdout)) {
		return &nlmAuthRejected{wrapped}
	}
	return wrapped
}

// logNLMAuthRejected emits an explicit ERROR when a provisioning step failed
// because nlm's login was rejected, so a dead login is not buried in WARN
// lines. No-op for any other failure. err is already stderr-sanitized.
func logNLMAuthRejected(step, scopeKind, scopeID string, err error) {
	if !isNLMAuthError(err) {
		return
	}
	slog.Error("nlm auth rejected — re-login required (nlm login / auth refresh)",
		"step", step, "scope_kind", scopeKind, "scope_id", scopeID, "error", err)
}

// http401Re matches 401 only when it is named as an HTTP status, so a duration
// or an id fragment containing 401 does not count.
var http401Re = regexp.MustCompile(`(?i)\b(?:http(?:/[0-9.]+)?|status(?:[ _-]?code)?)\s*[:=]?\s*401\b`)

// nlmAuthMarkers are lower-cased substrings that indicate nlm rejected the
// stored login (expired/invalid cookies, 401) rather than a transient failure.
var nlmAuthMarkers = []string{
	"authentication expired",
	"authentication failed",
	"authentication error",
	"not authenticated",
	"cookies have expired",
	"cookies are expired",
	"cookie has expired",
	"session expired",
	"session may have expired",
	"login required",
	"nlm login",
	"unauthorized",
}

// textSaysNLMAuth reports whether text reads like a rejected nlm login. Line
// breaks are folded first: nlm wraps long lines, which can split a marker.
func textSaysNLMAuth(text string) bool {
	msg := strings.Join(strings.Fields(strings.ToLower(text)), " ")
	for _, m := range nlmAuthMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return http401Re.MatchString(msg)
}

// nlmAuthRejected marks an nlm failure whose full stderr showed a rejected
// login. The runner decides this before truncation; the message is unchanged.
type nlmAuthRejected struct{ err error }

func (e *nlmAuthRejected) Error() string { return e.err.Error() }
func (e *nlmAuthRejected) Unwrap() error { return e.err }

// isNLMAuthError reports whether err is an nlm authentication rejection: marked
// by the runner, or readable from the error message.
func isNLMAuthError(err error) bool {
	if err == nil {
		return false
	}
	var marked *nlmAuthRejected
	if errors.As(err, &marked) {
		return true
	}
	var msg string
	// Unwrap-friendly: the message already carries "…: <stderr>".
	msg = err.Error()
	for e := errors.Unwrap(err); e != nil; e = errors.Unwrap(e) {
		msg += " " + e.Error()
	}
	return textSaysNLMAuth(msg)
}
