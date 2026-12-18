package cmd

import (
	"fmt"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
)

func TestFormatAgentErrorNoAnswer(t *testing.T) {
	err := fmt.Errorf("llm call: %w", providers.ErrAgyNoAnswer)
	if got := formatAgentError(err); got != "（這次沒有取得回覆內容，請再問一次。）" {
		t.Errorf("got %q", got)
	}
	for _, channel := range []string{"telegram", "discord", "slack", "lineworks"} {
		if hideErrorFrom(channel, err) {
			t.Errorf("%s: the notice must be delivered", channel)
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
