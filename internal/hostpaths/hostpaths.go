// Package hostpaths keeps this host's directories out of text shown to users.
// Only directories that really are this host's are hidden; other paths, such as
// /tmp/x in an instruction, are left exactly as written.
package hostpaths

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Placeholder replaces a hidden path.
const Placeholder = "（主機路徑）"

var (
	webURL = regexp.MustCompile(`(?i)https?://[^\s<>()\[\]"'\x{0080}-\x{10FFFF}` + "`" + `]+`)
	mdLink = regexp.MustCompile(`!?\[([^\]\n]*)\]\(\s*(?:(?i:file://))?([^()\n]+?)\)`)
)

// Hide replaces this host's home, data and work directories, and anything under
// them, with Placeholder. A path marked MEDIA: is left for attachment handling.
func Hide(text string, extraRoots []string) string {
	return hide(text, roots(extraRoots), nil)
}

// HideRefs is Hide that also returns the host paths it found, for the caller to
// act on. They are never to be shown or logged.
func HideRefs(text string, extraRoots []string) (string, []string) {
	var refs []string
	text = hide(text, roots(extraRoots), func(path string) {
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			home, _ := os.UserHomeDir()
			path = filepath.Join(home, rest)
		}
		refs = append(refs, path)
	})
	return text, refs
}

func hide(text string, roots []string, found func(path string)) string {
	if len(roots) == 0 {
		return text
	}
	var urls []string
	text = webURL.ReplaceAllStringFunc(text, func(u string) string {
		urls = append(urls, u)
		return "\x00"
	})
	text = mdLink.ReplaceAllStringFunc(text, func(m string) string {
		sub := mdLink.FindStringSubmatch(m)
		if match("", sub[2], roots) == 0 {
			return m
		}
		if found != nil {
			found(sub[2])
		}
		return replace(sub[1], roots, nil)
	})
	text = replace(text, roots, found)
	for _, u := range urls {
		text = strings.Replace(text, "\x00", u, 1)
	}
	return text
}

var configured sync.Map // dir -> struct{}

// AddRoot registers a configured directory of this host, such as a workspace
// set only in the config file.
func AddRoot(dir string) { configured.Store(dir, struct{}{}) }

// roots lists the directories to hide, longest first.
func roots(extra []string) []string {
	home, _ := os.UserHomeDir()
	home = strings.TrimRight(home, "/")
	var out []string
	add := func(dir string) {
		dir = strings.TrimRight(dir, "/")
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		out = append(out, dir)
		if rel, ok := strings.CutPrefix(dir, home+"/"); ok && home != "" {
			out = append(out, "~/"+rel)
		}
	}
	configured.Range(func(k, _ any) bool {
		dir, _ := k.(string)
		extra = append(slices.Clip(extra), dir)
		return true
	})
	for _, dir := range append([]string{home, os.Getenv("GOCLAW_DATA_DIR"), os.Getenv("GOCLAW_WORKSPACE")}, extra...) {
		add(dir)
		if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dir {
			add(resolved)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

func replace(text string, roots []string, found func(path string)) string {
	var out []byte
	for i := 0; i < len(text); {
		n := match(text[:i], text[i:], roots)
		if n == 0 || strings.HasSuffix(text[:i], "MEDIA:") {
			out = append(out, text[i])
			i++
			continue
		}
		n = spaced(text[:i], text[i:], n)
		if len(out) >= 7 && strings.EqualFold(string(out[len(out)-7:]), "file://") {
			out = out[:len(out)-7]
		}
		out = append(out, Placeholder...)
		if found != nil {
			found(wholePath(text[i:], n))
		}
		i += n
	}
	return string(out)
}

// spaced extends a match of n bytes at the start of s over a path that holds
// spaces or other marks: to the closing quote, or to a file or directory that
// exists.
func spaced(before, s string, n int) int {
	line, _, _ := strings.Cut(s, "\n")
	if len(line) <= n {
		return n
	}
	for _, quote := range []string{"`", "\"", "'"} {
		if strings.HasSuffix(strings.TrimSuffix(before, "file://"), quote) {
			if end := strings.Index(line, quote); end > n {
				return end
			}
		}
	}
	// Without a space the match already covers the directories; a last name in
	// another script stays, as the file's name.
	if end := longestExisting(line, "", true); end > n && strings.ContainsFunc(line[n:end], unicode.IsSpace) {
		return end
	}
	return n
}

// wholePath extends a match of n bytes over names that tail leaves in place,
// such as a last file name in another script.
func wholePath(s string, n int) string {
	for n < len(s) && s[n] == '/' {
		end := strings.IndexFunc(s[n+1:], endsSegment)
		if end < 0 {
			return s
		}
		n += 1 + end
	}
	return s[:n]
}

// match returns the length of the host path at the start of s, or 0. before is
// the text ahead of s.
//
// A one-level root such as /app or /data is also an ordinary segment of other
// paths (src/app/page.tsx), so it only counts where a path starts. Such a path
// glued to a flag (-I/app/x) is therefore not hidden.
func match(before, s string, roots []string) int {
	for _, root := range roots {
		rest, ok := strings.CutPrefix(s, root)
		// /home/ab must not match inside /home/abc.
		if !ok || rest != "" && isNameByte(rest[0]) {
			continue
		}
		if strings.LastIndexByte(root, '/') == 0 && !startsPath(before) {
			continue
		}
		return len(root) + tail(rest)
	}
	return 0
}

// startsPath reports whether a path written right after before begins there.
func startsPath(before string) bool {
	if before == "" || len(before) >= 7 && strings.EqualFold(before[len(before)-7:], "file://") {
		return true
	}
	c := before[len(before)-1]
	return !isNameByte(c) && c != '.' && c != '/'
}

// tail returns how much of s continues a path. A name in another script is
// taken only when a "/" follows it; otherwise it may be the sentence going on.
func tail(s string) int {
	n := 0
	for n < len(s) && s[n] == '/' {
		seg := s[n+1:]
		if end := strings.IndexFunc(seg, endsSegment); end >= 0 {
			seg = seg[:end]
		}
		after := n + 1 + len(seg)
		if after < len(s) && s[after] == '/' && !runsIntoProse(seg) {
			n = after
			continue
		}
		run := 0
		for run < len(seg) && isPathByte(seg[run]) {
			run++
		}
		if run = len(strings.TrimRight(seg[:run], ".")); run > 0 { // a full stop ends a sentence
			n += 1 + run
		}
		break
	}
	// The slash that closes a directory name.
	if n < len(s) && s[n] == '/' && (n+1 == len(s) || s[n+1] == ' ' || s[n+1] == '\n') {
		n++
	}
	return n
}

func endsSegment(r rune) bool {
	return r == '/' || unicode.IsSpace(r) || strings.ContainsRune("\"'`<>()[]|,;:。，、；：！？（）「」『』", r)
}

// runsIntoProse matches "a.txt的單價是3": a file name followed by a sentence.
func runsIntoProse(seg string) bool {
	_, ext, ok := strings.Cut(seg, ".")
	return ok && strings.IndexFunc(ext, func(r rune) bool { return r >= utf8.RuneSelf }) >= 0
}

func isNameByte(c byte) bool {
	return c == '_' || c == '-' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func isPathByte(c byte) bool { return isNameByte(c) || strings.IndexByte(".~%+@=", c) >= 0 }
