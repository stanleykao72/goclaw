package cmd

import (
	"os"
	"path/filepath"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/hostpaths"
)

// The gateway's directories are registered where they are resolved: replies
// must not show them, even when they are set only in the config file.

// gatewayWorkspace resolves and creates the default workspace.
func gatewayWorkspace(cfg *config.Config) string {
	workspace := config.ExpandHome(cfg.Agents.Defaults.Workspace)
	if !filepath.IsAbs(workspace) {
		workspace, _ = filepath.Abs(workspace)
	}
	os.MkdirAll(workspace, 0755)
	hostpaths.AddRoot(workspace)
	return workspace
}

// gatewayDataDir resolves the data directory; team and tenant directories live
// under it.
func gatewayDataDir(cfg *config.Config) string {
	dir := cfg.ResolvedDataDir()
	hostpaths.AddRoot(dir)
	return dir
}
