package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeNLMStderr_RedactsSecretsAndEmail(t *testing.T) {
	in := "Error: Authentication expired for alice.smith@example.com\n" +
		"Cookie: SID=g.a000abcdefghijklmnop; __Secure-1PSID=ABCDEFGH12345678\n" +
		"Authorization: Bearer ya29.a0AfH6SMBxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n" +
		"token=abcdef123456 api_key: sk-live-0123456789abcdef0123456789"
	got := sanitizeNLMStderr([]byte(in))
	for _, leak := range []string{"alice.smith", "example.com", "g.a000abcdefghijklmnop", "ABCDEFGH12345678",
		"ya29.a0AfH6SMB", "abcdef123456", "sk-live-0123456789abcdef"} {
		if strings.Contains(got, leak) {
			t.Fatalf("sanitized output leaks %q: %s", leak, got)
		}
	}
	if !strings.Contains(got, "Authentication expired") {
		t.Fatalf("diagnostic text lost: %s", got)
	}
}

// MINOR-8: known-hit cases that earlier slipped through.
func TestSanitizeNLMStderr_QuotedJSONAndPercentEncodedSecrets(t *testing.T) {
	cases := map[string]string{
		"double-quoted value":      `failed: token="abc def secretvalue1" next`,
		"single-quoted value":      `failed: password='hunter2 hunter3' next`,
		"json key/value":           `{"access_token": "ya29.SECRETSECRET", "x": 1}`,
		"json cookie":              `{"cookie":"SID=SECRETSECRET; HSID=SECRETTWO"}`,
		"at= key":                  `request failed at=AF1QipSECRETSECRETSECRET&other=1`,
		"at= after ampersand":      `f.req=x&at=AF1QipSECRETSECRET&other=1`,
		"at= after question mark":  `https://x/y?at=SECRETSECRET&z=1`,
		"percent-encoded token":    `token=ya29.a0%2FSECRETSECRET%3D%3D rest`,
		"percent in bearer":        `Authorization: Bearer ya29.a0%2FSECRETSECRET`,
		"cookie header with space": `Cookie: SID=SECRETONE; HSID=SECRETTWO; SSID=SECRETTHREE`,
	}
	for name, in := range cases {
		got := sanitizeNLMStderr([]byte(in))
		if strings.Contains(got, "SECRET") || strings.Contains(got, "hunter") || strings.Contains(got, "abc def") {
			t.Errorf("%s: leaked: %q", name, got)
		}
	}
}

// Ordinary English containing "at" must not be masked.
func TestSanitizeNLMStderr_PlainAtIsNotMasked(t *testing.T) {
	for _, in := range []string{
		"failed at: /usr/bin/nlm line 3",
		"error at = line 4",
		"stopped at: step two",
	} {
		got := sanitizeNLMStderr([]byte(in))
		if strings.Contains(got, "[REDACTED]") {
			t.Errorf("%q was over-masked: %q", in, got)
		}
	}
}

func TestSanitizeNLMStderr_TruncatesByRune(t *testing.T) {
	// Multibyte text longer than the cap: the cut must land on a rune boundary.
	got := sanitizeNLMStderr([]byte(strings.Repeat("認證過期 ", 200)))
	if !utf8.ValidString(got) {
		t.Fatalf("truncation split a multibyte rune: %q", got)
	}
	if n := utf8.RuneCountInString(strings.TrimSuffix(got, "…(truncated)")); n > nlmStderrMaxLen {
		t.Fatalf("kept %d runes, want <= %d", n, nlmStderrMaxLen)
	}
}

func TestSanitizeNLMStderr_Truncates(t *testing.T) {
	got := sanitizeNLMStderr([]byte(strings.Repeat("a b ", 1000)))
	if len(got) > nlmStderrMaxLen+len("…(truncated)") {
		t.Fatalf("len = %d, want <= %d", len(got), nlmStderrMaxLen+len("…(truncated)"))
	}
	if !strings.HasSuffix(got, "(truncated)") {
		t.Fatalf("missing truncation marker: %q", got[len(got)-20:])
	}
}

func TestDefaultNLMRunner_StderrInError(t *testing.T) {
	_, err := defaultNLMRunner(context.Background(), "sh",
		[]string{"-c", "echo 'boom: login rejected for bob@example.org' >&2; exit 1"})
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "exit status 1") {
		t.Fatalf("exit status lost: %s", msg)
	}
	if !strings.Contains(msg, "login rejected") {
		t.Fatalf("stderr not in error: %s", msg)
	}
	if strings.Contains(msg, "bob@example.org") {
		t.Fatalf("email leaked: %s", msg)
	}
	var ee interface{ ExitCode() int }
	if !errors.As(err, &ee) {
		t.Fatalf("wrapped error must still unwrap to *exec.ExitError")
	}
}

// End to end: a fake cookie / token printed by the subprocess must not reach
// the returned error (hence never the log line built from it).
func TestDefaultNLMRunner_FakeCookieNeverInError(t *testing.T) {
	_, err := defaultNLMRunner(context.Background(), "sh", []string{"-c",
		"echo 'Cookie: SID=FAKESIDVALUE0123456789abcdef; __Secure-1PSIDTS=FAKEPSIDTS9876543210zyxwvu' >&2; " +
			"echo 'token=FAKETOKEN123456 Authorization: Bearer FAKEBEARER0123456789abcdefghij' >&2; exit 1"})
	if err == nil {
		t.Fatal("expected error")
	}
	for _, leak := range []string{"FAKESIDVALUE", "FAKEPSIDTS", "FAKETOKEN", "FAKEBEARER"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("secret %q leaked into error: %s", leak, err.Error())
		}
	}
}

func TestIsNLMAuthError(t *testing.T) {
	yes := []string{
		"exit status 1: Authentication expired. Run 'nlm login'",
		"exit status 1: Error: cookies have expired",
		"exit status 1: not authenticated",
		"exit status 1: HTTP 401 Unauthorized",
		"exit status 1: please run nlm login again",
	}
	for _, s := range yes {
		if !isNLMAuthError(errors.New(s)) {
			t.Errorf("want auth error: %q", s)
		}
	}
	no := []string{"exit status 1: notebook not found", "context deadline exceeded", "exit status 2: usage"}
	for _, s := range no {
		if isNLMAuthError(errors.New(s)) {
			t.Errorf("want NOT auth error: %q", s)
		}
	}
	if isNLMAuthError(nil) {
		t.Error("nil is not an auth error")
	}
}
