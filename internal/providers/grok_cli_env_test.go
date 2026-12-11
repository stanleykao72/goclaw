package providers

import (
	"strings"
	"testing"
)

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		m[k] = v
	}
	return m
}

// Fix round C1: the grok subprocess gets an allow-list environment, not the
// gateway's whole environment (which holds the database DSN, gateway token,
// encryption key and provider keys).
func TestFilterGrokEnv_AllowListOnly(t *testing.T) {
	in := []string{
		"PATH=/usr/bin", "HOME=/home/u", "LANG=en_US.UTF-8", "LC_ALL=C", "LC_CTYPE=UTF-8",
		"TERM=xterm", "TMPDIR=/tmp", "TZ=UTC", "USER=u", "SHELL=/bin/sh",
		"XDG_CONFIG_HOME=/home/u/.config", "XDG_DATA_HOME=/home/u/.local/share",
		"GOCLAW_FAKE_SECRET=s3cret", "GOCLAW_POSTGRES_DSN=postgres://x", "OPENAI_API_KEY=k",
		"AWS_SECRET_ACCESS_KEY=k", "GROK_SANDBOX=off", "GROK_FOO=1", "CUSTOM_TOKEN=t",
	}
	got := envMap(filterGrokEnv(in, nil))
	for _, k := range []string{"PATH", "HOME", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "TMPDIR", "TZ", "USER", "SHELL", "XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		if _, ok := got[k]; !ok {
			t.Errorf("%s must be passed to the grok subprocess", k)
		}
	}
	for _, k := range []string{"GOCLAW_FAKE_SECRET", "GOCLAW_POSTGRES_DSN", "OPENAI_API_KEY", "AWS_SECRET_ACCESS_KEY", "CUSTOM_TOKEN", "GROK_SANDBOX", "GROK_FOO"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s must NOT reach the grok subprocess", k)
		}
	}
}

func TestFilterGrokEnv_ConfiguredExtrasAreAdded(t *testing.T) {
	in := []string{"PATH=/bin", "HTTPS_PROXY=http://p", "SSL_CERT_FILE=/c", "MYCORP_X=1", "MYCORP_Y=2", "GOCLAW_FAKE_SECRET=s"}
	got := envMap(filterGrokEnv(in, []string{"HTTPS_PROXY", "SSL_CERT_FILE", "MYCORP_*"}))
	for _, k := range []string{"HTTPS_PROXY", "SSL_CERT_FILE", "MYCORP_X", "MYCORP_Y"} {
		if _, ok := got[k]; !ok {
			t.Errorf("configured extra %s missing", k)
		}
	}
	if _, ok := got["GOCLAW_FAKE_SECRET"]; ok {
		t.Error("an unlisted secret leaked with extras configured")
	}
	// GROK* stays stripped even if someone lists it (nested-session conflicts).
	got = envMap(filterGrokEnv([]string{"GROK_SANDBOX=off"}, []string{"GROK_*", "GROK_SANDBOX"}))
	if len(got) != 0 {
		t.Errorf("GROK* must never be passed: %v", got)
	}
}

// Fix round C3: the isolation flags are wired but off by default.
func TestGrokCLIExtraArgs_DefaultEmptyAndConfigured(t *testing.T) {
	if got := NewGrokCLIProvider("grok").extraArgs(); len(got) != 0 {
		t.Fatalf("default command line must be unchanged, extra args = %v", got)
	}
	p := NewGrokCLIProvider("grok",
		WithGrokCLIDisallowedTools("a,b"), WithGrokCLIToolsAllow("x"), WithGrokCLISandbox("strict"))
	want := []string{"--disallowed-tools", "a,b", "--tools", "x", "--sandbox", "strict"}
	got := p.extraArgs()
	if len(got) != len(want) {
		t.Fatalf("extra args = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("extra args = %v, want %v", got, want)
		}
	}
}
