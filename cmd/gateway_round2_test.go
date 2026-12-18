package cmd

import (
	"path/filepath"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/hostpaths"
)

// Directories set only in the config file are hidden once resolved.
func TestGatewayRegistersItsDirectories(t *testing.T) {
	ws, data := filepath.Join(t.TempDir(), "ws"), filepath.Join(t.TempDir(), "data")
	cfg := &config.Config{DataDir: data}
	cfg.Agents.Defaults.Workspace = ws
	for name, dir := range map[string]string{"workspace": gatewayWorkspace(cfg), "data": gatewayDataDir(cfg)} {
		if got := hostpaths.Hide(dir+"/a.txt", nil); got != hostpaths.Placeholder {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestOutboundMediaKeepsConversationDir(t *testing.T) {
	var msg bus.OutboundMessage
	appendMediaToOutbound(&msg, []agent.MediaResult{{Path: "/w/a.pdf", Root: "/w"}})
	if len(msg.Media) != 1 || msg.Media[0].Root != "/w" {
		t.Errorf("media=%+v", msg.Media)
	}
}

func TestOutboundKeepsMentionedFiles(t *testing.T) {
	var msg bus.OutboundMessage
	appendResultToOutbound(&msg, &agent.RunResult{MentionedFiles: []string{"/w/a.pdf"}})
	if len(msg.MentionedFiles) != 1 {
		t.Errorf("message=%+v", msg)
	}
}
