package lineworks

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	mdFence     = regexp.MustCompile("^\\s*(`{3,}|~{3,})(.*)$")
	mdHeading   = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+`)
	mdListItem  = regexp.MustCompile(`^([ \t]*)[-*+][ \t]+(.*)$`)
	mdRule      = regexp.MustCompile(`^[ \t]*([-*_][ \t]*){3,}$`)
	mdDelimiter = regexp.MustCompile(`^:?-+:?$`)
	mdLanguage  = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_+#.-]*)?$`)
	// Spans whose "**" is literal text, not a bold marker: inline code, and URLs.
	// A URL ends at a bracket, full-width punctuation, or a "*" that is not
	// followed by more of the URL.
	mdLiteral = regexp.MustCompile("`[^`]*`|(?i:https?://)[^\\s<>()（）「」、，。！？：；*]+" +
		"(?:\\*{1,2}[/A-Za-z0-9_=&%-][^\\s<>()（）「」、，。！？：；*]*)*")
	// Only absolute URLs: "arr[i](x)" in prose must not be read as a link.
	mdLink = regexp.MustCompile(`!?\[([^\[\]]*)\]\(((?:https?://|mailto:)(?:[^()\s]|\([^()\s]*\))+)\)`)
)

// markdownToPlainText renders an agent reply for LINE WORKS, which shows plain
// text only. Fenced code content is copied untouched; anything that does not
// parse cleanly is kept as written rather than risk dropping content.
func markdownToPlainText(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	fence := ""
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if m := mdFence.FindStringSubmatch(line); m != nil {
			switch {
			case fence == "" && !(m[1][0] == '`' && strings.Contains(m[2], "`")):
				fence = m[1]
				// A language name is markup; anything else on the line is content.
				if info := strings.TrimSpace(m[2]); !mdLanguage.MatchString(info) {
					out = append(out, info)
				}
				continue
			case fence != "" && strings.HasPrefix(m[1], fence) && strings.TrimSpace(m[2]) == "":
				fence = ""
				continue
			}
		}
		if fence != "" {
			out = append(out, line)
			continue
		}
		if table, used := convertTable(lines[i:]); used > 0 {
			for _, row := range table {
				out = append(out, inlineToPlain(row))
			}
			i += used - 1
			continue
		}
		if mdHeading.MatchString(line) {
			line = mdHeading.ReplaceAllString(line, "")
		} else if m := mdListItem.FindStringSubmatch(line); m != nil && !mdRule.MatchString(line) {
			line = m[1] + "・" + m[2]
		}
		out = append(out, inlineToPlain(line))
	}
	return strings.Join(out, "\n")
}

// stripMarkers removes paired bold markers and all backticks. A "**" between
// two ASCII letters or digits ("2**10", "a**b") that closes no real bold, in a path wildcard
// ("src/**/*.go"), without a partner, or inside code or a URL is kept.
func stripMarkers(line string) string {
	literal := mdLiteral.FindAllStringIndex(line, -1)
	var drop []int
	open := -1
	for i := 0; i+1 < len(line); i++ {
		if line[i] != '*' || line[i+1] != '*' {
			continue
		}
		for len(literal) > 0 && literal[0][1] <= i {
			literal = literal[1:]
		}
		if len(literal) > 0 && literal[0][0] <= i {
			continue
		}
		end := i + 2
		for end < len(line) && line[end] == '*' {
			end++
		}
		// "***x***" is bold plus italic: take two stars and leave the third.
		if n := end - i; n <= 3 {
			before, after := byte(' '), byte(' ')
			if i > 0 {
				before = line[i-1]
			}
			if end < len(line) {
				after = line[end]
			}
			closes := open >= 0 && before != ' ' && before != '\t'
			// An opener that does not follow a letter or digit is real bold, so
			// its closer goes whatever comes next ("工時**120**h").
			bold := closes && (open == 0 || !isAlnum(line[open-1]))
			switch {
			case isWildcard(before, after):
			case isDigit(before) && isDigit(after): // "2**10" is arithmetic
			case !bold && isAlnum(before) && isAlnum(after):
			case closes:
				drop = append(drop, open, i)
				open = -1
			case after != ' ' && after != '\t':
				open = i
			}
		}
		i = end - 1
	}

	var b strings.Builder
	from := 0
	for _, at := range drop {
		b.WriteString(line[from:at])
		from = at + 2
	}
	b.WriteString(line[from:])
	return strings.ReplaceAll(b.String(), "`", "")
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// isAlnum reports an ASCII letter or digit. CJK text is deliberately not
// included: it is written without spaces around bold.
func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// isWildcard reports whether the bytes around "**" make it a path glob. A bare
// "/" is not enough: "**核准**/**駁回**" is two bold words.
func isWildcard(before, after byte) bool {
	return before == '/' && (after == '/' || after == ' ') ||
		after == '/' && (before == ' ' || before == '*')
}

func inlineToPlain(line string) string {
	line = stripMarkers(line)
	return mdLink.ReplaceAllStringFunc(line, func(s string) string {
		m := mdLink.FindStringSubmatch(s)
		if m[1] == "" || m[1] == m[2] {
			return m[2]
		}
		return m[1] + "（" + m[2] + "）"
	})
}

// convertTable converts the table starting at lines[0] and reports how many
// input lines it consumed. A table whose rows do not all match the header's
// column count is returned verbatim; used == 0 means lines[0] starts no table.
func convertTable(lines []string) (out []string, used int) {
	if len(lines) < 2 || !strings.Contains(lines[0], "|") || !strings.Contains(lines[1], "|") {
		return nil, 0
	}
	header, delim := tableCells(lines[0]), tableCells(lines[1])
	if len(header) != len(delim) {
		return nil, 0
	}
	for _, d := range delim {
		if !mdDelimiter.MatchString(d) {
			return nil, 0
		}
	}

	used = 2
	var rows [][]string
	wellFormed := true
	for used < len(lines) && strings.Contains(lines[used], "|") && !mdFence.MatchString(lines[used]) {
		row := tableCells(lines[used])
		wellFormed = wellFormed && len(row) == len(header)
		rows = append(rows, row)
		used++
	}
	if !wellFormed {
		return lines[:used], used
	}

	// Up to two columns the rows do not repeat the header, so state it once.
	if len(header) <= 2 || len(rows) == 0 {
		sep := "："
		if len(header) > 2 {
			sep = "、"
		}
		if title := strings.Join(header, sep); strings.Trim(title, sep) != "" {
			out = append(out, title)
		}
	} else if header[0] != "" {
		out = append(out, "【"+header[0]+"】")
	}
	for _, row := range rows {
		var values []string
		for i := 1; i < len(row); i++ {
			switch {
			case row[i] == "":
			case len(header) == 2:
				values = append(values, row[i])
			default:
				values = append(values, labelled(header[i], row[i]))
			}
		}
		item := row[0]
		if len(values) > 0 {
			if item != "" {
				item += "："
			}
			item += strings.Join(values, "、")
		}
		out = append(out, "・"+item)
	}
	return out, used
}

// labelled joins a column name and its value. A closing full-width bracket
// already separates them visually, so no space is added after one.
func labelled(name, value string) string {
	name = stripMarkers(name)
	if name == "" {
		return value
	}
	if last, _ := utf8.DecodeLastRuneInString(name); strings.ContainsRune("）】」", last) {
		return name + value
	}
	return name + " " + value
}

// tableCells splits a table row on unescaped pipes, ignoring the outer pair.
func tableCells(line string) []string {
	line = strings.TrimPrefix(strings.TrimSpace(line), "|")
	var cells []string
	var cell strings.Builder
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '\\' && i+1 < len(line) && line[i+1] == '|':
			cell.WriteByte('|')
			i++
		case line[i] == '|':
			cells = append(cells, strings.TrimSpace(cell.String()))
			cell.Reset()
			if i == len(line)-1 {
				return cells
			}
		default:
			cell.WriteByte(line[i])
		}
	}
	return append(cells, strings.TrimSpace(cell.String()))
}
