package agent

import (
	"path/filepath"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/hostpaths"
)

func TestAgentWorkspaceIsHidden(t *testing.T) {
	dir := agentWorkspaceDir(filepath.Join(t.TempDir(), "own"))
	if got := hostpaths.Hide(dir+"/a.txt", nil); got != hostpaths.Placeholder {
		t.Errorf("got %q", got)
	}
}
