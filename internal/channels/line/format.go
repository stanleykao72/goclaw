package line

import (
	"regexp"
	"strings"
	"unicode/utf16"
)

var (
	codeSpanRe = regexp.MustCompile("(?s)```.*?```|`[^`\n]+`")
	boldRe     = regexp.MustCompile(`\*\*([^\s*](?:[^\n]*?[^\s*])?)\*\*`)
)

// formatForLINE drops the markers of **bold** spans, which LINE would show
// literally. Code is left untouched, and so is every asterisk that is not part
// of a bold span.
func formatForLINE(text string) string {
	var b strings.Builder
	last := 0
	for _, loc := range codeSpanRe.FindAllStringIndex(text, -1) {
		b.WriteString(boldRe.ReplaceAllString(text[last:loc[0]], "$1"))
		b.WriteString(text[loc[0]:loc[1]])
		last = loc[1]
	}
	b.WriteString(boldRe.ReplaceAllString(text[last:], "$1"))
	return strings.TrimSpace(b.String())
}

// splitMessage splits text into chunks of at most maxUnits UTF-16 code units,
// the unit LINE counts its text limit in. It prefers line breaks and never
// cuts through a character. Blank chunks are dropped: LINE rejects them.
func splitMessage(text string, maxUnits int) []string {
	var parts []string
	add := func(s string) {
		if s = strings.Trim(s, "\n"); strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	for {
		cut := utf16Offset(text, maxUnits)
		if cut == len(text) {
			add(text)
			return parts
		}
		if nl := strings.LastIndexByte(text[:cut], '\n'); nl > 0 {
			cut = nl + 1
		}
		add(text[:cut])
		text = text[cut:]
	}
}

// utf16Offset returns the byte offset of the longest prefix of s that holds
// whole characters and at most units UTF-16 code units.
func utf16Offset(s string, units int) int {
	n := 0
	for i, r := range s {
		n += max(utf16.RuneLen(r), 1)
		if n > units {
			return i
		}
	}
	return len(s)
}
