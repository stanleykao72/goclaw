package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

func TestFormatAgentErrorNoAnswer(t *testing.T) {
	for _, cause := range []error{providers.ErrAgyNoAnswer, agycli.ErrNotSent} {
		err := fmt.Errorf("llm call: %w", cause)
		if got := formatAgentError(err); got != "（這次沒有取得回覆內容，請再問一次。）" {
			t.Errorf("%v: got %q", cause, got)
		}
		for _, channel := range []string{"telegram", "discord", "slack", "lineworks"} {
			if hideErrorFrom(channel, err) {
				t.Errorf("%v: %s: the notice must be delivered", cause, channel)
			}
		}
	}
	if !hideErrorFrom("telegram", fmt.Errorf("HTTP 500")) {
		t.Error("technical errors stay off public channels")
	}
}

func TestFormatAgentErrorBlocked(t *testing.T) {
	err := fmt.Errorf("llm call: %w", providers.ErrAgyBlocked)
	if got := formatAgentError(err); got != providers.AgyBlockedNotice {
		t.Errorf("got %q", got)
	}
	if hideErrorFrom("telegram", err) || hideErrorFrom("lineworks", err) {
		t.Error("the notice must be delivered")
	}
}

// With a fallback chain the failure of the last provider is inside a summary.
func TestFormatAgentErrorAgyNeverStarted(t *testing.T) {
	notStarted := fmt.Errorf("agy-cli: new session: %w: %w", agycli.ErrNotSent, context.DeadlineExceeded)
	other := fmt.Errorf("HTTP 500")
	for _, tc := range []struct {
		attempts []error
		notice   bool
	}{{[]error{notStarted}, true}, {[]error{other, notStarted}, true}, {[]error{notStarted, other}, false}} {
		sum := &providers.FailoverSummaryError{}
		for _, err := range tc.attempts {
			sum.Attempts = append(sum.Attempts, providers.FailoverAttempt{Err: err})
		}
		if got := formatAgentError(sum) == providers.AgyNoAnswerNotice; got != tc.notice || hideErrorFrom("telegram", sum) == tc.notice {
			t.Errorf("%v: notice=%v", tc.attempts, got)
		}
		// Webhooks and delegation go by these.
		var timeout net.Error
		if errors.Is(sum, context.DeadlineExceeded) || errors.As(sum, &timeout) {
			t.Errorf("%v: the summary passes for a timeout", tc.attempts)
		}
	}
}
