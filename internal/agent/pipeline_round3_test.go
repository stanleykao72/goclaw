package agent

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

type round3Provider struct {
	stubProvider
	resp    providers.ChatResponse
	options map[string]any
}

func (p *round3Provider) Chat(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	p.options = req.Options
	resp := p.resp
	return &resp, nil
}

func round3Run(t *testing.T, base string, userTurn bool, reply func(dir string) providers.ChatResponse, forward ...string) (*RunResult, *round3Provider, string) {
	t.Helper()
	loop := newArtifactTestLoop(base)
	loop.tools = tools.NewRegistry()
	provider := &round3Provider{}
	loop.provider = provider
	req := RunRequest{SessionKey: "agent:worker:lineworks:direct:user-1", UserID: "user-1", Channel: "lineworks",
		ChatID: "user-1", PeerKind: "direct", Message: "hi", RunID: "r1", UserTurn: userTurn}
	probe := req
	setup, err := loop.injectContext(context.Background(), &probe)
	if err != nil {
		t.Fatal(err)
	}
	dir := tools.ConversationDir(setup.ctx)
	os.MkdirAll(dir, 0o755)
	provider.resp = reply(dir)
	for _, path := range forward {
		req.ForwardMedia = append(req.ForwardMedia, bus.MediaFile{Path: path, MimeType: "image/png"})
	}
	result, err := loop.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return result, provider, dir
}

// MEDIA: lines are stripped from the reply; what they pointed at is still
// reported, inside the conversation directory or not.
func TestRunReportsStrippedMediaLines(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var file string
	result, _, _ := round3Run(t, t.TempDir(), false, func(dir string) providers.ChatResponse {
		file = filepath.Join(dir, "a.txt")
		os.WriteFile(file, []byte("x"), 0o600)
		return providers.ChatResponse{Content: "好了\nMEDIA:" + file + "\n檔案：MEDIA:~/w/x.txt", FinishReason: "stop"}
	})
	resolved, _ := filepath.EvalSymlinks(file)
	home := os.Getenv("HOME")
	if strings.Contains(result.Content, "MEDIA:") || len(result.Media) != 0 {
		t.Fatalf("content=%q media=%+v", result.Content, result.Media)
	}
	if !slices.Contains(result.MentionedFiles, resolved) || !slices.Contains(result.MentionedFiles, home+"/w/x.txt") {
		t.Errorf("mentioned=%q", result.MentionedFiles)
	}
}

// An image from the model is stored outside the conversation directory; only
// that image is allowed from there.
func TestRunGivesGeneratedImagesTheirDirectory(t *testing.T) {
	base := t.TempDir()
	png := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n-test"))
	draw := func(string) providers.ChatResponse {
		return providers.ChatResponse{Content: "畫好了", FinishReason: "stop",
			Images: []providers.ImageContent{{MimeType: "image/png", Data: png}}}
	}
	result, _, conv := round3Run(t, base, false, draw)
	if len(result.Media) != 1 {
		t.Fatalf("media=%+v", result.Media)
	}
	m := result.Media[0]
	if conv == "" || m.Root != filepath.Dir(m.Path) || filepath.Base(m.Root) != "media" {
		t.Errorf("conv=%q media=%+v", conv, m)
	}
	// Anything else from that directory gets the conversation directory, so the
	// channel refuses it.
	other := filepath.Join(m.Root, "other.png")
	os.WriteFile(other, []byte("another"), 0o600)
	result, _, conv = round3Run(t, base, false, draw, other)
	for _, got := range result.Media {
		if got.Path == other && got.Root != conv {
			t.Errorf("another file was let out: %+v", got)
		}
	}
	if len(result.Media) != 2 {
		t.Errorf("media=%+v", result.Media)
	}
}

func TestRunMarksUserTurns(t *testing.T) {
	for _, userTurn := range []bool{true, false} {
		_, provider, _ := round3Run(t, t.TempDir(), userTurn, func(string) providers.ChatResponse {
			return providers.ChatResponse{Content: "好", FinishReason: "stop"}
		})
		if got, _ := provider.options[providers.OptUserTurn].(bool); got != userTurn {
			t.Errorf("userTurn=%v option=%v", userTurn, got)
		}
	}
}
