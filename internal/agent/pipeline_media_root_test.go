package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

type pathReplyProvider struct {
	stubProvider
	reply func() *providers.ChatResponse
}

func (p *pathReplyProvider) Chat(context.Context, providers.ChatRequest) (*providers.ChatResponse, error) {
	return p.reply(), nil
}

// A run stamps the conversation directory on its media and reports the files
// there that the reply points at, also those a provider took out of the text.
func TestRunCarriesConversationDir(t *testing.T) {
	root := t.TempDir()
	loop := newArtifactTestLoop(root)
	loop.tools = tools.NewRegistry()
	var file string
	provider := &pathReplyProvider{reply: func() *providers.ChatResponse {
		return &providers.ChatResponse{Content: "好了", FinishReason: "stop", HiddenPaths: []string{file, "/etc/hosts"}}
	}}
	loop.provider = provider
	req := RunRequest{SessionKey: "agent:worker:lineworks:direct:user-1", UserID: "user-1", Channel: "lineworks",
		ChatID: "user-1", PeerKind: "direct", Message: "hi", RunID: "r1"}
	probe := req
	setup, err := loop.injectContext(context.Background(), &probe)
	if err != nil {
		t.Fatal(err)
	}
	dir := tools.ConversationDir(setup.ctx)
	os.MkdirAll(dir, 0o755)
	file = filepath.Join(dir, "a.txt")
	os.WriteFile(file, []byte("x"), 0o600)
	req.ForwardMedia = []bus.MediaFile{{Path: file, MimeType: "text/plain"}}
	result, err := loop.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Media) != 1 || result.Media[0].Root != dir || dir == "" {
		t.Errorf("dir=%q media=%+v", dir, result.Media)
	}
	resolved, _ := filepath.EvalSymlinks(file)
	if !slices.Equal(result.MentionedFiles, []string{resolved}) {
		t.Errorf("mentioned=%q", result.MentionedFiles)
	}
}
