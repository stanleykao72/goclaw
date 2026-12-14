package tools

import (
	"errors"
	"log/slog"
	"regexp"
	"strings"
)

// nlmStderrMaxLen caps how much nlm stderr is carried into an error message.
const nlmStderrMaxLen = 300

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
// truncates to nlmStderrMaxLen. Redaction runs BEFORE truncation so a secret
// cut in half is never emitted.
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
		s = string(r[:nlmStderrMaxLen]) + "…(truncated)"
	}
	return s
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

// http401Re matches a standalone "401" (not a fragment of an id).
var http401Re = regexp.MustCompile(`\b401\b`)

// nlmAuthMarkers are lower-cased substrings that indicate nlm rejected the
// stored login (expired/invalid cookies, 401) rather than a transient failure.
var nlmAuthMarkers = []string{
	"authentication expired",
	"authentication failed",
	"not authenticated",
	"cookies have expired",
	"cookie has expired",
	"session expired",
	"login required",
	"nlm login",
	"unauthorized",
	"expired",
}

// isNLMAuthError reports whether err looks like an nlm authentication
// rejection (judged from the sanitized stderr carried in the error message).
func isNLMAuthError(err error) bool {
	if err == nil {
		return false
	}
	var msg string
	// Unwrap-friendly: the message already carries "…: <stderr>".
	msg = strings.ToLower(err.Error())
	for e := errors.Unwrap(err); e != nil; e = errors.Unwrap(e) {
		msg += " " + strings.ToLower(e.Error())
	}
	for _, m := range nlmAuthMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return http401Re.MatchString(msg)
}
