package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/usage/caps"
)

// TestIsExternalChannel ensures the whitelist matches actual channel type
// constants — a mismatch here silently leaks internal error strings to end
// users (e.g. "zalo" vs "zalo_oa"/"zalo_personal"). Always compare against
// channels.Type* constants, never string literals.
func TestIsExternalChannel(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		channelType string
		want        bool
	}{
		// Public-facing platforms — errors must be suppressed.
		{"facebook", channels.TypeFacebook, true},
		{"telegram", channels.TypeTelegram, true},
		{"discord", channels.TypeDiscord, true},
		{"feishu", channels.TypeFeishu, true},
		{"whatsapp", channels.TypeWhatsApp, true},
		{"zalo_oa", channels.TypeZaloOA, true},
		{"zalo_personal", channels.TypeZaloPersonal, true},
		{"pancake", channels.TypePancake, true},
		{"slack", channels.TypeSlack, true},
		{"mattermost", channels.TypeMattermost, true},

		// Internal / unknown channel types — errors must still surface.
		{"ws", "ws", false},
		{"empty", "", false},
		{"unknown", "myplatform", false},
		// "line" is a Pancake sub-platform, not a top-level channel type.
		{"line_not_top_level", "line", false},
		// Legacy short "zalo" string must NOT match — real constants are zalo_oa / zalo_personal.
		{"zalo_short_form", "zalo", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isExternalChannel(tc.channelType); got != tc.want {
				t.Fatalf("isExternalChannel(%q) = %v, want %v", tc.channelType, got, tc.want)
			}
		})
	}
}

// Spec gateway-api-cost-controls "Fallback fails": when the cap refused the
// primary and claude-cli fails too, LINE WORKS and LINE users get an explicit
// failure message (not silence) that does not leak provider internals.
func TestCapFallbackFailureReachesLineChannelsWithExplicitMessage(t *testing.T) {
	for _, ct := range []string{channels.TypeLineWorks, channels.TypeLine} {
		if isExternalChannel(ct) {
			t.Fatalf("%s is treated as external: its failure text would be suppressed", ct)
		}
	}
	capErr := fmt.Errorf("reserve usage: %w", caps.ErrCapExceeded)
	for name, cliErr := range map[string]error{
		"cli_server_error": &providers.HTTPError{Status: 500, Body: "cli down"},
		"cli_exec_error":   errors.New("claude-cli: exit status 1 (stderr: boom)"),
	} {
		t.Run(name, func(t *testing.T) {
			sum := &providers.FailoverSummaryError{Attempts: []providers.FailoverAttempt{
				{Candidate: providers.ModelCandidate{Provider: "anthropic-api", Model: "claude-sonnet-5-5"}, Err: capErr},
				{Candidate: providers.ModelCandidate{Provider: "claude-cli", Model: "sonnet"}, Err: cliErr},
			}}
			msg := formatAgentError(sum)
			if !strings.HasPrefix(msg, "⚠️") || len(msg) < 10 {
				t.Fatalf("message = %q, want an explicit failure notice", msg)
			}
			for _, leak := range []string{"anthropic-api", "usage cap", "claude-cli", "stderr"} {
				if strings.Contains(msg, leak) {
					t.Fatalf("message leaks %q: %s", leak, msg)
				}
			}
		})
	}
}

// G3: a cap refusal in the middle of a turn ends the turn with a plain
// "quota just ran out, please resend" message (not the generic failure line).
func TestMidTurnBudgetRefusalMessageAsksToResend(t *testing.T) {
	err := fmt.Errorf("run: %w", &providers.MidTurnBudgetError{Err: caps.ErrCapExceeded})
	got := formatAgentError(err)
	if !strings.HasPrefix(got, "⚠️") || !strings.Contains(strings.ToLower(got), "send") {
		t.Fatalf("message = %q, want a ⚠️ line asking the user to send again", got)
	}
	for _, leak := range []string{"claude", "cap exceeded", "stderr", "anthropic"} {
		if strings.Contains(strings.ToLower(got), leak) {
			t.Fatalf("message leaks %q: %q", leak, got)
		}
	}
	if got == formatAgentError(errors.New("boom")) {
		t.Fatal("must differ from the generic failure message")
	}
}
