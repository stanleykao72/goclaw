package providers

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

// errSession fails every prompt after the first n.
type errSession struct {
	fakeAgySession
	n   int
	err error
}

func (s *errSession) SendPrompt(ctx context.Context, text string) (agycli.TurnResult, error) {
	if s.n--; s.n < 0 {
		return agycli.TurnResult{}, s.err
	}
	return s.fakeAgySession.SendPrompt(ctx, text)
}

// A broken session is not kept: a message that was not sent goes to a new one at
// once, one that may have been sent is not sent again but the next turn works.
func TestAgyCLI_BrokenSessionIsReplaced(t *testing.T) {
	var made []*errSession
	setup := func(t *testing.T, n int, err error) *AgyCLIProvider {
		made = nil
		p := NewAgyCLIProvider("agy", WithAgyCLIWorkDir(t.TempDir()),
			withAgyCLISessionFactory(func(context.Context, agycli.SessionOptions) (agySession, error) {
				s := &errSession{n: n, err: err}
				made = append(made, s)
				return s, nil
			}))
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	ctx := context.Background()

	p := setup(t, 1, fmt.Errorf("gone: %w", agycli.ErrNotSent))
	for _, text := range []string{"a", "b"} {
		if _, err := p.Chat(ctx, chatReq("k", "", text)); err != nil {
			t.Fatalf("%s: %v", text, err)
		}
	}
	if len(made) != 2 || made[0].closes() != 1 || len(made[1].snapshotPrompts()) != 1 {
		t.Errorf("not sent: %d sessions", len(made))
	}

	p = setup(t, 0, agycli.ErrNotSent)
	if _, err := p.Chat(ctx, chatReq("k", "", "a")); !errors.Is(err, agycli.ErrNotSent) || len(made) != 2 {
		t.Errorf("never sent: err=%v, %d sessions", err, len(made))
	}

	p = setup(t, 0, errors.New("enter failed"))
	for i := 1; i <= 2; i++ {
		if _, err := p.Chat(ctx, chatReq("k", "", "a")); !errors.Is(err, ErrAgyNoAnswer) || len(made) != i {
			t.Errorf("maybe sent: err=%v, %d sessions, want %d", err, len(made), i)
		}
	}
}
