package providers

import (
	"context"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

// A new agy process for a conversation that already has turns (restart, idle
// reap) says so once.
func TestAgyCLISaysWhenHistoryIsLost(t *testing.T) {
	turns := []agycli.TurnResult{{Answer: "一"}, {Answer: "二"}}
	p := NewAgyCLIProvider("agy", WithAgyCLIWorkDir(t.TempDir()))
	defer p.Close()
	next := 0
	p.newSession = func(context.Context, agycli.SessionOptions) (agySession, error) {
		return turnsAgySession{turns, &next}, nil
	}
	ask := ChatRequest{Options: map[string]any{OptSessionKey: "k", OptUserTurn: true}, Messages: []Message{
		{Role: "user", Content: "q1"}, {Role: "assistant", Content: "a1"}, {Role: "user", Content: "q2"}}}
	for _, want := range []string{agyRestartedNotice + "\n\n一", "二"} {
		resp, err := p.Chat(context.Background(), ask)
		if err != nil || resp.Content != want {
			t.Errorf("err=%v resp=%+v want %q", err, resp, want)
		}
	}
}

// The paths a session took out of an answer reach the caller.
func TestAgyCLIReportsHiddenPaths(t *testing.T) {
	turns := []agycli.TurnResult{{Answer: "好", HiddenPaths: []string{"/w/a.txt"}}}
	p := NewAgyCLIProvider("agy", WithAgyCLIWorkDir(t.TempDir()))
	defer p.Close()
	next := 0
	p.newSession = func(context.Context, agycli.SessionOptions) (agySession, error) {
		return turnsAgySession{turns, &next}, nil
	}
	resp, err := p.Chat(context.Background(), askWith(map[string]any{OptSessionKey: "k"}))
	if err != nil || len(resp.HiddenPaths) != 1 {
		t.Errorf("err=%v resp=%+v", err, resp)
	}
}
