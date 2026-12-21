package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// An agent that works in the workspace root sees the gateway's own files there;
// they are not sent as attachments.
func TestMessageDoesNotAttachDeniedFiles(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"config.json", "report.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := NewMessageTool(root, true)
	m.DenyPaths("config.json")
	for name, want := range map[string]bool{"config.json": false, "./config.json": false, filepath.Join(root, "config.json"): false, "report.txt": true} {
		if _, ok := m.resolveMediaPath(context.Background(), "MEDIA:"+name); ok != want {
			t.Errorf("%s: attached=%v", name, ok)
		}
	}
}
