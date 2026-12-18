package lineworks

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"
)

// textLen measures text in UTF-16 code units. LINE WORKS documents its cap in
// characters without saying how supplementary characters (emoji) count, so they
// count as two, the stricter reading.
func textLen(text string) int {
	n := 0
	for _, r := range text {
		n += utf16.RuneLen(r)
	}
	return n
}

// prefixLen returns the byte length of the longest prefix of whole runes that
// is at most maxLen long by textLen.
func prefixLen(text string, maxLen int) int {
	n := 0
	for i, r := range text {
		if n += utf16.RuneLen(r); n > maxLen {
			return i
		}
	}
	return len(text)
}

// splitMessage splits text into chunks of at most maxLen characters (textLen),
// preferring to break at newline boundaries.
func splitMessage(text string, maxLen int) []string {
	if prefixLen(text, maxLen) == len(text) {
		return []string{text}
	}

	var parts []string
	// A blank chunk would arrive as an empty bubble, so it is left out.
	add := func(part string) {
		if strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	for prefixLen(text, maxLen) < len(text) {
		cut := cutPoint(text, maxLen)
		add(text[:cut])
		text = text[cut:]
	}
	add(text)
	return parts
}

// unsplittable matches spans a hard cut must not land inside.
// A URL may hold non-ASCII path segments but ends at a space, an angle bracket
// (a mention tag may follow directly) or full-width punctuation.
var unsplittable = regexp.MustCompile(`(?i:https?://|mailto:)[^\s<>（）「」，。、]+|<m [^<>]*>`)

// spanLookahead is how far past a cut the span search reads: enough to see the
// whole of a mention tag or a URL scheme that straddles it. It keeps each cut
// independent of the length of the text.
const spanLookahead = 256

// cutPoint returns the byte offset at which to end a chunk of an over-long
// text: after the last newline that fits, else on a rune boundary outside any
// URL or mention tag.
func cutPoint(text string, maxLen int) int {
	cut := prefixLen(text, maxLen)
	if idx := strings.LastIndex(text[:cut], "\n"); idx > 0 {
		return idx + 1
	}
	window := text[:min(len(text), cut+spanLookahead)]
	for _, span := range unsplittable.FindAllStringIndex(window, -1) {
		// A span longer than a whole chunk (start 0) has to be cut anyway.
		if span[0] > 0 && span[0] < cut && cut < span[1] {
			return span[0]
		}
	}
	return cut
}

const (
	truncatedHead = "，內容過長，只顯示前 %d 則"
	truncatedTail = "\n（內容過長，後面未顯示，請縮小範圍再問）"
)

// numberedChunks splits a reply into at most maxChunks messages of at most
// maxLen characters (textLen) each, labelled "（i/N）" when there is more than
// one. dropped is the number of characters left out. maxChunks must be a single
// digit, which keeps every label the same length.
func numberedChunks(text string, maxLen, maxChunks int) (chunks []string, dropped int) {
	text = strings.TrimRightFunc(text, unicode.IsSpace)
	if textLen(text) <= maxLen {
		return []string{text}, 0
	}
	label := func(i, n int, note string) string { return fmt.Sprintf("（%d/%d%s）\n", i, n, note) }
	labelLen := textLen(label(1, maxChunks, ""))
	head := fmt.Sprintf(truncatedHead, maxChunks)

	split := func(first, last int) (out []string, rest string) {
		rest = text
		for rest != "" && len(out) < maxChunks {
			budget := maxLen - labelLen
			if len(out) == 0 {
				budget -= first
			}
			if len(out) == maxChunks-1 {
				budget -= last
			}
			cut := len(rest)
			if prefixLen(rest, budget) < len(rest) {
				cut = cutPoint(rest, budget)
			}
			if c := strings.Trim(rest[:cut], "\n"); strings.TrimSpace(c) != "" {
				out = append(out, c)
			}
			rest = strings.TrimLeft(rest[cut:], "\n")
		}
		return out, rest
	}

	note := ""
	out, rest := split(0, 0)
	if rest != "" {
		note = head
		out, rest = split(textLen(head), textLen(truncatedTail))
		if rest == "" {
			note = ""
		}
	}
	// Only blank runs pushed the text over the limit.
	if len(out) == 1 && note == "" {
		return out, textLen(rest)
	}
	for i := range out {
		n := ""
		if i == 0 {
			n = note
		}
		out[i] = label(i+1, len(out), n) + out[i]
	}
	if note != "" {
		out[len(out)-1] += truncatedTail
	}
	return out, textLen(rest)
}

// formatForLineWorks strips markdown markers that LINE WORKS text messages do
// not render. Mirrors line/format.go formatForLINE: LINE WORKS plain-text
// content has no markdown support, so bold/inline-code markers would otherwise
// leak through as literal asterisks/backticks.
func formatForLineWorks(text string) string {
	// Remove bold markers: **text** → text
	text = strings.ReplaceAll(text, "**", "")
	// Remove inline code markers: `text` → text
	text = strings.ReplaceAll(text, "`", "")
	return text
}
