package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nextlevelbuilder/goclaw/internal/hostpaths"
)

// mediaLineTargets lists what the MEDIA: references in content point at.
func mediaLineTargets(content, dir string) []string {
	var out []string
	for _, ref := range hostpaths.MediaRefs(content, dir) {
		out = append(out, ref.Path)
	}
	return out
}

// resolveMediaLines makes those targets absolute. Unlike other mentions they
// are reported wherever they point: the reply tried to attach them.
func resolveMediaLines(dir string, targets []string) []string {
	var out []string
	for _, p := range targets {
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			home, _ := os.UserHomeDir()
			p = filepath.Join(home, rest)
		} else if !filepath.IsAbs(p) && dir != "" {
			p = filepath.Join(dir, p)
		}
		if parent, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
			p = filepath.Join(parent, filepath.Base(p))
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// mentionedFiles lists the files of the conversation directory dir that a reply
// points at, whether the path is still in content or a provider took it out.
func mentionedFiles(dir, content string, hidden []string) []string {
	if dir == "" {
		return nil
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil
	}
	_, refs := hostpaths.HideRefs(content, []string{dir})
	var out []string
	for _, p := range append(refs, hidden...) {
		parent, err := filepath.EvalSymlinks(filepath.Dir(p))
		if err != nil {
			continue
		}
		p = filepath.Join(parent, filepath.Base(p))
		rel, err := filepath.Rel(root, p)
		if err != nil || !filepath.IsLocal(rel) || slices.Contains(out, p) {
			continue
		}
		if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() {
			out = append(out, p)
		}
	}
	return out
}
