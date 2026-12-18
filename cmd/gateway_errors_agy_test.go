package cmd

import (
	"fmt"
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
