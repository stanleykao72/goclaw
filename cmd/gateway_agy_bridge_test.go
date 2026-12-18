package cmd

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/gateway"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
)

// cron.command_enabled reaches the rules agy is started with: cron is denied
// only where a cron job may be a shell command.
func TestWireAgyBridgeDeniesCommandCrons(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not available on PATH")
	}
	t.Setenv("AGY_CONFIG_DIR", t.TempDir())
	t.Setenv("AGY_APP_DIR", t.TempDir())
	bin := filepath.Join(t.TempDir(), "agy.sh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '? for shortcuts'\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, commands := range []bool{false, true} {
		work := t.TempDir()
		agy := providers.NewAgyCLIProvider(bin, providers.WithAgyCLIWorkDir(work))
		registry := providers.NewRegistry(nil)
		registry.Register(agy)
		listeners := gateway.NewBridgeSessionListeners(http.NotFoundHandler(), "token", nil, nil)
		wireAgyBridge(registry, listeners, "token", commands)

		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second) // the stand-in never answers
		_, _ = agy.Chat(ctx, providers.ChatRequest{Messages: []providers.Message{{Role: "user", Content: "q"}},
			Options: map[string]any{providers.OptSessionKey: "k", providers.OptAgentID: "11111111-1111-1111-1111-111111111111"}})
		cancel()
		_ = agy.Close()
		listeners.CloseAll()

		files, _ := filepath.Glob(filepath.Join(work, "*", ".agents", "goclaw-settings.json"))
		if len(files) != 1 {
			t.Fatalf("settings files: %v", files)
		}
		rules, _ := os.ReadFile(files[0])
		if got := strings.Contains(string(rules), `"mcp(goclaw-bridge/cron)"`); got != commands {
			t.Errorf("command crons %v: cron denied=%v", commands, got)
		}
	}
}
