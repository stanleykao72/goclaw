package providers

import (
	"context"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

// After a timed-out or stopped turn the next agy process knows nothing of the
// conversation: the first reply from it says so, once.
func TestAgyCLISaysWhenTheConversationRestarted(t *testing.T) {
	turns := []agycli.TurnResult{{TimedOut: true}, {Answer: "一"}, {Answer: "二"}}
	p := NewAgyCLIProvider("agy", WithAgyCLIWorkDir(t.TempDir()))
	defer p.Close()
	next := 0
	p.newSession = func(context.Context, agycli.SessionOptions) (agySession, error) {
		return turnsAgySession{turns, &next}, nil
	}
	ask := askWith(map[string]any{OptSessionKey: "k", OptUserTurn: true})
	p.Chat(context.Background(), ask)
	for _, want := range []string{agyRestartedNotice + "\n\n一", "二"} {
		resp, err := p.Chat(context.Background(), ask)
		if err != nil || resp.Content != want {
			t.Errorf("err=%v resp=%+v want %q", err, resp, want)
		}
	}
}

type turnsAgySession struct {
	turns []agycli.TurnResult
	next  *int
}

func (s turnsAgySession) SendPrompt(context.Context, string) (agycli.TurnResult, error) {
	*s.next++
	return s.turns[*s.next-1], nil
}
func (turnsAgySession) Close() error { return nil }
