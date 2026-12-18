package providers

import (
	"context"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

// Only a user's own turn is told that history was lost, also when another kind
// of turn started the new process.
func TestAgyCLINoticeOnlyOnAUserTurn(t *testing.T) {
	turns := []agycli.TurnResult{{Answer: "一"}, {Answer: "二"}, {Answer: "三"}}
	p := NewAgyCLIProvider("agy", WithAgyCLIWorkDir(t.TempDir()))
	defer p.Close()
	next := 0
	p.newSession = func(context.Context, agycli.SessionOptions) (agySession, error) {
		return turnsAgySession{turns, &next}, nil
	}
	history := []Message{{Role: "user", Content: "q1"}, {Role: "assistant", Content: "a1"}, {Role: "user", Content: "q2"}}
	for i, want := range []string{"一", agyRestartedNotice + "\n\n二", "三"} {
		opts := map[string]any{OptSessionKey: "k"}
		if i > 0 {
			opts[OptUserTurn] = true
		}
		resp, err := p.Chat(context.Background(), ChatRequest{Options: opts, Messages: history})
		if err != nil || resp.Content != want {
			t.Errorf("turn %d: err=%v resp=%+v want %q", i, err, resp, want)
		}
	}
}
