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

// G3 + G12 (user ruling 858.b): a cap refusal in the middle of a turn ends the
// turn with a plain message (not the generic failure line). Some actions may
// already have run, so it must NOT tell the user to resend the same request;
// when a cap-exempt candidate can serve the next turn it says to check first
// and continue, and when nothing can (a resend would be refused again) it only
// explains that the quota is used up.
func TestMidTurnBudgetRefusalMessageWarnsAboutPartialWork(t *testing.T) {
	err := fmt.Errorf("run: %w", &providers.MidTurnBudgetError{Err: caps.ErrCapExceeded, CanDegrade: true})
	got := formatAgentError(err)
	low := strings.ToLower(got)
	if !strings.HasPrefix(got, "⚠️") || !strings.Contains(low, "may already have been") || !strings.Contains(low, "check") {
		t.Fatalf("message = %q, want a ⚠️ line saying some actions may already have run and to check first", got)
	}
	if strings.Contains(low, "send it again") || strings.Contains(low, "resend it") && !strings.Contains(low, "do not") {
		t.Fatalf("message = %q, must not ask the user to resend the same request", got)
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

// With nothing cap-exempt to fall back on, a resend would be refused again, so
// the message only says the quota is used up (no "send again", no "continue").
func TestMidTurnBudgetRefusalWithoutFallbackOnlyExplainsQuota(t *testing.T) {
	got := formatAgentError(&providers.MidTurnBudgetError{Err: caps.ErrCapExceeded, CanDegrade: false})
	low := strings.ToLower(got)
	if !strings.HasPrefix(got, "⚠️") || !strings.Contains(low, "used up") || !strings.Contains(low, "may already have been") {
		t.Fatalf("message = %q, want the quota-used-up explanation (and the partial-work warning)", got)
	}
	for _, bad := range []string{"send", "again", "continue"} {
		if strings.Contains(low, bad) {
			t.Fatalf("message = %q must not contain %q when a resend cannot succeed", got, bad)
		}
	}
	if got == formatAgentError(&providers.MidTurnBudgetError{Err: caps.ErrCapExceeded, CanDegrade: true}) {
		t.Fatal("the two cases must differ")
	}
}

// G18: a message too large for the CLI's argument limit must tell the user to
// shorten it (resending the same text can never succeed), not the generic
// "try again" text.
func TestOversizedMessageTellsTheUserToShortenIt(t *testing.T) {
	direct := fmt.Errorf("claude-cli: %w (200000 bytes, limit 98304)", providers.ErrCLIMessageTooLarge)
	viaFailover := error(&providers.FailoverSummaryError{Attempts: []providers.FailoverAttempt{
		{Classification: providers.FailoverClassification{Kind: "reason"}, Err: direct},
	}})
	for name, err := range map[string]error{"direct": direct, "via failover summary": viaFailover} {
		got := formatAgentError(err)
		low := strings.ToLower(got)
		if !strings.HasPrefix(got, "⚠️") || !strings.Contains(low, "too long") || !strings.Contains(low, "shorten") {
			t.Fatalf("%s: message = %q, want a 'too long, shorten it' message", name, got)
		}
		if strings.Contains(low, "try again") {
			t.Fatalf("%s: message = %q must not suggest a plain retry", name, got)
		}
	}
}
