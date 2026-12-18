package hostpaths

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MediaRef is one "MEDIA:" reference in a text. text[Start:End] is the marker
// with its path and the quotes around the path.
type MediaRef struct {
	Start, End int
	Path       string // as written, without file://
}

const mediaMarker = "MEDIA:"

// maxPathBytes bounds the search for where a path ends.
const maxPathBytes = 512

var closers = map[rune]rune{'"': '"', '\'': '\'', '`': '`', '(': ')', '[': ']', '<': '>', '（': '）', '「': '」', '『': '』'}

// MediaRefs finds the files that a text's MEDIA: references name. A relative
// path is looked up in dir. A web address is not a file.
func MediaRefs(text, dir string) []MediaRef {
	var out []MediaRef
	for at := 0; ; {
		i := strings.Index(text[at:], mediaMarker)
		if i < 0 {
			return out
		}
		i += at
		at = i + len(mediaMarker)
		line, _, _ := strings.Cut(text[at:], "\n")
		start := at
		// What closes the path: a quote right after the marker, or what was
		// opened right before it.
		var closer string
		if r, n := utf8.DecodeRuneInString(line); closers[r] != 0 {
			closer, line, start = string(closers[r]), line[n:], start+n
		}
		opened := closer != ""
		if !opened {
			before := text[:i]
			if strings.HasSuffix(before, "**") {
				closer = "**"
			} else if r, _ := utf8.DecodeLastRuneInString(before); closers[r] != 0 {
				closer = string(closers[r])
			}
		}
		if len(line) >= 7 && strings.EqualFold(line[:7], "file://") {
			line, start = line[7:], start+7
		}
		lower := strings.ToLower(line[:min(len(line), 8)])
		if strings.HasPrefix(lower, "http:") || strings.HasPrefix(lower, "https:") ||
			strings.HasPrefix(lower, "www.") || strings.HasPrefix(lower, "data:") {
			continue
		}
		n := pathEnd(line, dir, closer)
		if n == 0 {
			continue
		}
		ref := MediaRef{Start: i, End: start + n, Path: line[:n]}
		if opened && strings.HasPrefix(line[n:], closer) {
			ref.End += len(closer)
		}
		out = append(out, ref)
		at = ref.End
	}
}

// pathEnd says how much of s, the rest of a line, is the path. A file that
// exists decides; then what wraps the path; then where a path usually stops.
func pathEnd(s, dir, closer string) int {
	if n := longestExisting(s, dir, false); n > 0 {
		return n
	}
	if closer != "" {
		if n := strings.Index(s, closer); n >= 0 {
			return n
		}
	}
	if n := strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`<>，。、「」", r)
	}); n >= 0 {
		s = s[:n]
	}
	for {
		r, n := utf8.DecodeLastRuneInString(s)
		switch {
		case s == "":
			return 0
		case strings.ContainsRune(".,;:!?*_~}]】』；：！？", r),
			r == ')' && strings.Count(s, ")") > strings.Count(s, "("),
			r == '）' && strings.Count(s, "）") > strings.Count(s, "（"):
			s = s[:len(s)-n]
		default:
			return len(s)
		}
	}
}

// longestExisting returns the length of the longest prefix of s that names a
// file on disk (also a directory if dirs is set), or 0. A prefix may end only
// where a name could be followed by something else.
func longestExisting(s, dir string, dirs bool) int {
	s = s[:min(len(s), maxPathBytes)]
	var ends []int
	for i, r := range s {
		// "_" closes italics as well as sitting inside names.
		if i > 0 && !(r < utf8.RuneSelf && r != '_' && isNameByte(byte(r))) {
			ends = append(ends, i)
		}
	}
	ends = append(ends, len(s))
	// Every candidate is tried: stopping early would miss the real end of a
	// path that much text follows.
	for k := len(ends) - 1; k >= 0; k-- {
		p := s[:ends[k]]
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			home, _ := os.UserHomeDir()
			p = filepath.Join(home, rest)
		} else if !filepath.IsAbs(p) {
			if dir == "" {
				continue
			}
			p = dir + string(filepath.Separator) + p
		}
		if info, err := os.Lstat(p); err == nil && (dirs || !info.IsDir()) {
			return ends[k]
		}
	}
	return 0
}
