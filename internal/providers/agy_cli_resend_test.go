package providers

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/cron"
	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

var scriptedMu sync.Mutex // sessions of one test share their records

type scriptedAgySession struct {
	turn  agycli.TurnResult
	calls *int
}

func (s scriptedAgySession) SendPrompt(context.Context, string) (agycli.TurnResult, error) {
	scriptedMu.Lock()
	defer scriptedMu.Unlock()
	*s.calls++
	return s.turn, nil
}
func (scriptedAgySession) Close() error { return nil }

func scriptedAgy(t *testing.T, turn agycli.TurnResult) (p *AgyCLIProvider, opened *[]agycli.SessionOptions, calls *int) {
	t.Helper()
	p = NewAgyCLIProvider("agy", WithAgyCLIWorkDir(t.TempDir()))
	t.Cleanup(func() { p.Close() })
	opened, calls = new([]agycli.SessionOptions), new(int)
	p.newSession = func(_ context.Context, o agycli.SessionOptions) (agySession, error) {
		scriptedMu.Lock()
		defer scriptedMu.Unlock()
		*opened = append(*opened, o)
		return scriptedAgySession{turn, calls}, nil
	}
	return p, opened, calls
}

func askWith(opts map[string]any) ChatRequest {
	req := askAgy
	req.Options = opts
	return req
}

func TestAgyCLIOnlyCallsWithoutEffectsFallBack(t *testing.T) {
	for name, tc := range map[string]struct {
		opts     map[string]any
		fallback int
	}{
		"summary":  {nil, 1},
		"chat":     {map[string]any{OptSessionKey: "k"}, 0},
		"subagent": {map[string]any{OptSideEffects: true}, 0},
	} {
		primary, _, _ := scriptedAgy(t, agycli.TurnResult{})
		backup, _, backupCalls := scriptedAgy(t, agycli.TurnResult{Answer: "備援"})
		fb := NewModelFallbackProvider(FallbackCandidate{Provider: primary, ProviderName: "agy", Model: "a"},
			[]FallbackCandidate{{Provider: backup, ProviderName: "other", Model: "b"}}, 0, false)
		for range 3 {
			_, err := fb.Chat(context.Background(), askWith(tc.opts))
			if tc.fallback == 0 && !errors.Is(err, ErrAgyNoAnswer) {
				t.Errorf("%s: err=%v", name, err)
			}
		}
		if *backupCalls != 3*tc.fallback {
			t.Errorf("%s: backup called %d times", name, *backupCalls)
		}
	}
}

func TestAgyCLINoAnswerIsNotRunAgainByCron(t *testing.T) {
	runs := 0
	cron.ExecuteWithRetry(func() (string, error) { runs++; return "", ErrAgyNoAnswer }, cron.DefaultRetryConfig())
	if runs != 1 {
		t.Errorf("runs=%d", runs)
	}
}

func TestAgyCLITimedOutSessionIsNotReused(t *testing.T) {
	p, opened, _ := scriptedAgy(t, agycli.TurnResult{TimedOut: true})
	for range 2 {
		p.Chat(context.Background(), askWith(map[string]any{OptSessionKey: "k"}))
	}
	if len(*opened) != 2 {
		t.Errorf("sessions opened: %d", len(*opened))
	}
}

func TestAgyCLISessionOptions(t *testing.T) {
	p, opened, _ := scriptedAgy(t, agycli.TurnResult{Answer: "好"})
	p.Chat(context.Background(), askAgy)
	p.Chat(context.Background(), askWith(map[string]any{OptSessionKey: "k", OptTenantID: "t1"}))
	p.Chat(context.Background(), askWith(map[string]any{OptSessionKey: "k2", OptTenantID: "t1"}))
	o := *opened
	if !o[0].ScreenOnly || o[1].ScreenOnly {
		t.Errorf("ScreenOnly: %v %v", o[0].ScreenOnly, o[1].ScreenOnly)
	}
	want, _ := p.ensureWorkDir("t1", "k")
	without, _ := p.ensureWorkDir("", "k")
	if o[1].Workdir != want || want == without {
		t.Errorf("tenant not part of the workdir: %q", o[1].Workdir)
	}
}
