package providers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

type emptyAgySession struct{}

func (emptyAgySession) SendPrompt(context.Context, string) (agycli.TurnResult, error) {
	return agycli.TurnResult{Answer: "  \n"}, nil
}
func (emptyAgySession) Close() error { return nil }

func emptyAgyProvider(t *testing.T) *AgyCLIProvider {
	t.Helper()
	p := NewAgyCLIProvider("agy", WithAgyCLIWorkDir(t.TempDir()))
	t.Cleanup(func() { p.Close() })
	p.newSession = func(context.Context, agycli.SessionOptions) (agySession, error) { return emptyAgySession{}, nil }
	return p
}

var askAgy = ChatRequest{Messages: []Message{{Role: "user", Content: "問"}}}

// No caller may receive stand-in text as if the model had said it.
func TestAgyCLINoAnswerIsAnError(t *testing.T) {
	p := emptyAgyProvider(t)
	resp, err := p.Chat(context.Background(), askAgy)
	if !errors.Is(err, ErrAgyNoAnswer) || resp != nil {
		t.Errorf("resp=%v err=%v", resp, err)
	}
	chunks := 0
	_, err = p.ChatStream(context.Background(), askAgy, func(StreamChunk) { chunks++ })
	if !errors.Is(err, ErrAgyNoAnswer) || chunks != 0 {
		t.Errorf("stream: chunks=%d err=%v", chunks, err)
	}
}

func TestAgyCLICancelledTurnReportsCancellation(t *testing.T) {
	p := emptyAgyProvider(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Chat(ctx, askAgy); !errors.Is(err, context.Canceled) {
		t.Errorf("err=%v", err)
	}
}

func TestAgyCLIWorkDirIsPerKeyAndTenant(t *testing.T) {
	p := emptyAgyProvider(t)
	seen := map[string]string{}
	long := strings.Repeat("長", 200)
	for _, k := range [][2]string{{"t1", "agent:a:team:t1:x"}, {"t1", "agent:a:team-t1:x"}, {"t2", "agent:a:team:t1:x"},
		{"t1", ""}, {"t1", "default"}, {"t1", long + "1"}, {"t1", long + "2"}} {
		dir, err := p.ensureWorkDir(k[0], k[1])
		if err != nil {
			t.Fatalf("%q: %v", k, err)
		}
		if other, dup := seen[dir]; dup {
			t.Errorf("%q shares a directory with %q", k, other)
		}
		if !utf8.ValidString(filepath.Base(dir)) {
			t.Errorf("%q: directory name is cut mid-character", k)
		}
		seen[dir] = k[1]
	}
}

func TestAgyCLIWorkDirFailureIsAnError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir")
	os.WriteFile(file, nil, 0o600)
	p := NewAgyCLIProvider("agy", WithAgyCLIWorkDir(file))
	defer p.Close()
	p.newSession = func(context.Context, agycli.SessionOptions) (agySession, error) {
		t.Error("session started in a shared directory")
		return emptyAgySession{}, nil
	}
	if _, err := p.Chat(context.Background(), askAgy); err == nil {
		t.Error("want an error")
	}
}

// A turn ended over permission prompts is a no-answer (never sent again) with
// its own notice, and its process is not reused.
func TestAgyCLIBlockedTurn(t *testing.T) {
	p, opened, _ := scriptedAgy(t, agycli.TurnResult{TimedOut: true, Blocked: true})
	for range 2 {
		_, err := p.Chat(context.Background(), askWith(map[string]any{OptSessionKey: "k"}))
		var once interface{ NoResend() bool }
		if !errors.Is(err, ErrAgyNoAnswer) || !errors.As(err, &once) || !once.NoResend() || AgyNotice(err) != AgyBlockedNotice {
			t.Errorf("err=%v notice=%q", err, AgyNotice(err))
		}
	}
	if len(*opened) != 2 {
		t.Errorf("sessions opened: %d", len(*opened))
	}
	if AgyNotice(ErrAgyNoAnswer) != AgyNoAnswerNotice {
		t.Error("an ordinary no-answer keeps its notice")
	}
}

func TestAgyCLITellsAgyAboutTheBridge(t *testing.T) {
	p, opened, _ := scriptedAgy(t, agycli.TurnResult{Answer: "好"})
	p.Chat(context.Background(), askWith(map[string]any{OptSessionKey: "without"}))
	p.writeBridgeConfig = func(map[string]any) (string, error) { return "", nil }
	p.SetBridge(&fakeBridgeListeners{}, "token")
	p.Chat(context.Background(), askWith(map[string]any{OptSessionKey: "with", OptAgentID: "11111111-1111-1111-1111-111111111111"}))
	p.DenyBridgeTools("cron")
	p.Chat(context.Background(), askWith(map[string]any{OptSessionKey: "denied", OptAgentID: "11111111-1111-1111-1111-111111111111"}))
	if d := (*opened)[2].BridgeDenied; len(d) != 1 || d[0] != "cron" {
		t.Errorf("denied=%v", d)
	}
	if (*opened)[0].BridgeServer != "" || (*opened)[1].BridgeServer == "" {
		t.Errorf("opened=%+v", *opened)
	}
}
