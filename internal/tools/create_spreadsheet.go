package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"

	"github.com/nextlevelbuilder/goclaw/internal/sessions"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

const createSpreadsheetName = "create_spreadsheet"

// The assistant has to write every cell out in one tool call, so these follow
// what a model can copy reliably, not what the file format can hold.
const (
	sheetMaxSheets  = 10
	sheetMaxColumns = 30
	sheetMaxRows    = 500 // data rows over all sheets
	sheetMaxCells   = 10000
	sheetMaxBytes   = 5 << 20 // both the content sent in and the finished file
	// Excel's own limit per cell; the library silently cuts anything longer.
	sheetMaxCellChars = excelize.TotalCellChars
	// Excel keeps 15 significant digits and turns the rest into zeros.
	sheetMaxDigits = 15
)

// Values of the allowed_conversations setting.
const (
	SpreadsheetDirectOnly     = "direct"
	SpreadsheetDirectAndGroup = "direct_and_group"
)

const (
	spreadsheetNoPaste = "Do not paste the whole table into this conversation instead."
	spreadsheetRefusal = "Excel files can only be made in a private chat with the assistant. " +
		"Tell the user to ask for this file in a private chat. " + spreadsheetNoPaste
	// The user may already be in a private chat, so do not send them to one.
	spreadsheetUnknownRefusal = "The system cannot tell whether this conversation is a private chat, so no Excel file can be made here. " +
		"Tell the user that Excel files are not available in this conversation. " + spreadsheetNoPaste
)

// spreadsheetHowToSend goes before the MEDIA: reference. Such a reference in the
// final answer is taken out without sending anything.
const spreadsheetHowToSend = "Make and send the file with these tools only, never with commands or scripts: " +
	"send it by calling the message tool, not in your final answer. The message to send is "

// CreateSpreadsheetTool turns tabular data the assistant already holds into an
// .xlsx file in the conversation's own directory. It does not send the file.
type CreateSpreadsheetTool struct {
	global    store.BuiltinToolStore
	tenant    store.BuiltinToolTenantConfigStore
	permStore store.ConfigPermissionStore
}

// NewCreateSpreadsheetTool builds the tool. The settings stores are read on each
// call instead of BuiltinToolSettingsFromCtx, because calls that come through the
// MCP bridge carry no tool settings in their context.
func NewCreateSpreadsheetTool(global store.BuiltinToolStore, tenant store.BuiltinToolTenantConfigStore, permStore store.ConfigPermissionStore) *CreateSpreadsheetTool {
	return &CreateSpreadsheetTool{global: global, tenant: tenant, permStore: permStore}
}

func (t *CreateSpreadsheetTool) Name() string { return createSpreadsheetName }

func (t *CreateSpreadsheetTool) Description() string {
	return fmt.Sprintf("Create an Excel file (.xlsx) from tabular data you already have, saved in this conversation's working directory. "+
		"Every row must come from a query result: copy values exactly and never fill in, estimate or invent a value. "+
		"Limits: %d data rows over all sheets, %d columns, %d cells, %d sheets, %d characters per cell, %d MB. "+
		"If there is more data, do not copy part of it: tell the user how many rows there are and ask them to narrow the query. "+
		"The file is not sent. "+spreadsheetHowToSend+"MEDIA:<filename>.",
		sheetMaxRows, sheetMaxColumns, sheetMaxCells, sheetMaxSheets, sheetMaxCellChars, sheetMaxBytes>>20)
}

func (t *CreateSpreadsheetTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"filename": map[string]any{
				"type":        "string",
				"description": "File name without a directory, in the user's language. An existing file is never replaced; the result gives the name used.",
			},
			"sheets": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name": map[string]any{"type": "string", "description": "Sheet name, at most 31 characters"},
						"columns": map[string]any{
							"type": "array",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"name": map[string]any{"type": "string", "description": "Column heading"},
									"kind": map[string]any{
										"type": "string",
										"enum": []string{"text", "number", "date", "datetime"},
										"description": "text: kept exactly, use it for codes, document numbers, phone and account numbers. " +
											"number: plain digits such as 1234.5, no thousands separator, unit or currency sign. " +
											"date: YYYY-MM-DD. " +
											"datetime: YYYY-MM-DD HH:MM[:SS], already converted to the user's time zone.",
									},
								},
								"required": []string{"name", "kind"},
							},
						},
						"rows": map[string]any{
							"type":        "array",
							"description": "Data rows without the heading. Each row has one string per column, in column order; an empty string is an empty cell.",
							"items": map[string]any{
								"type":  "array",
								"items": map[string]any{"type": "string"},
							},
						},
					},
					"required": []string{"name", "columns", "rows"},
				},
			},
		},
		"required": []string{"filename", "sheets"},
	}
}

func (t *CreateSpreadsheetTool) Execute(ctx context.Context, args map[string]any) *Result {
	if IsDelegationArtifactRun(ctx) {
		return ErrorResult("create_spreadsheet is not available inside a delegated run")
	}
	switch conversationKindFromCtx(ctx) {
	case conversationDirect:
	case conversationGroup:
		if !t.groupsAllowed(ctx) {
			return ErrorResult(spreadsheetRefusal)
		}
	default:
		return ErrorResult(spreadsheetUnknownRefusal)
	}
	if err := store.CheckFileWriterPermission(ctx, t.permStore); err != nil {
		return ErrorResult(err.Error())
	}
	dir := ownConversationDir(ctx)
	if dir == "" {
		return ErrorResult("this conversation has no own working directory, so the file cannot be made here")
	}

	name, _ := args["filename"].(string)
	stem := spreadsheetStem(name)
	if stem == "" {
		return ErrorResult("filename is required")
	}
	renamed := ""
	if maskedInAnswers(stem) {
		stem = "spreadsheet"
		renamed = " The requested file name looked like a password or key, so it was replaced."
	}
	sheets, rows, err := parseSheets(args["sheets"])
	if err != nil {
		return ErrorResult(err.Error())
	}
	data, err := renderSheets(sheets)
	if err != nil {
		slog.Warn("create_spreadsheet: render failed", "error", err)
		return ErrorResult("the Excel file could not be built")
	}
	if len(data) > sheetMaxBytes {
		return ErrorResult(tooLarge())
	}
	file, err := writeNewFile(dir, stem, data)
	if err != nil {
		// The error text holds the host path; keep it in the log.
		slog.Warn("create_spreadsheet: write failed", "error", err)
		return ErrorResult("the Excel file could not be saved")
	}
	return NewResult(fmt.Sprintf("Created %s (%d sheet(s), %d data row(s)).%s It has not been sent yet. %sMEDIA:%s",
		file, len(sheets), rows, renamed, spreadsheetHowToSend, file))
}

// maskedInAnswers reports whether the registry would mask a file called stem in
// the tool's answer, which would leave the assistant with a name that does not
// exist. The number is the longest one writeNewFile may add.
func maskedInAnswers(stem string) bool {
	name := stem + "_1000.xlsx"
	return ScrubCredentials(name) != name
}

// --- Who may use it ---

type conversationKind int

const (
	conversationUnknown conversationKind = iota
	conversationDirect
	conversationGroup
)

// conversationKindFromCtx tells a private chat from a group. Scheduled runs count
// as a group. The session key and the peer kind must agree, because some callers
// always pass "direct"; anything else, team tasks included, is unknown. A real
// subagent carries its parent's key, so SubagentDenyAlways is what stops it.
func conversationKindFromCtx(ctx context.Context) conversationKind {
	key := ToolSessionKeyFromCtx(ctx)
	if sessions.IsCronSession(key) || sessions.IsHeartbeatSession(key) {
		return conversationGroup
	}
	if sessions.IsSubagentSession(key) || sessions.IsTeamSession(key) {
		return conversationUnknown
	}
	_, rest := sessions.ParseSessionKey(key)
	parts := strings.Split(rest, ":") // {channel}:{kind}:{peer}[:...]
	if len(parts) < 3 || parts[1] != ToolPeerKindFromCtx(ctx) {
		return conversationUnknown
	}
	user := store.UserIDFromContext(ctx)
	groupUser := strings.HasPrefix(user, "group:") || strings.HasPrefix(user, "guild:")
	switch sessions.PeerKind(parts[1]) {
	case sessions.PeerDirect:
		if user != "" && !groupUser {
			return conversationDirect
		}
	case sessions.PeerGroup:
		return conversationGroup
	}
	return conversationUnknown
}

// groupsAllowed reads the setting, the tenant's value before the global one.
// Anything missing, unreadable or unknown means private chats only.
func (t *CreateSpreadsheetTool) groupsAllowed(ctx context.Context) bool {
	var raw json.RawMessage
	if t.tenant != nil {
		tenantID := store.TenantIDFromContext(ctx)
		if tenantID == uuid.Nil {
			return false // the tenant may have closed it; we cannot tell
		}
		var err error
		if raw, err = t.tenant.GetSettings(ctx, tenantID, createSpreadsheetName); err != nil {
			slog.Warn("create_spreadsheet: tenant settings unreadable, private chats only", "error", err)
			return false
		}
	}
	if len(raw) == 0 && t.global != nil {
		var err error
		if raw, err = t.global.GetSettings(ctx, createSpreadsheetName); err != nil {
			slog.Warn("create_spreadsheet: settings unreadable, private chats only", "error", err)
			return false
		}
	}
	var s struct {
		AllowedConversations string `json:"allowed_conversations"`
	}
	return json.Unmarshal(raw, &s) == nil && s.AllowedConversations == SpreadsheetDirectAndGroup
}

// ownConversationDir returns the working directory when it belongs to this
// conversation's user alone, else "". A shared directory would let others read
// the file, and file sending refuses to take files from one.
func ownConversationDir(ctx context.Context) string {
	ws, user := ToolWorkspaceFromCtx(ctx), store.UserIDFromContext(ctx)
	if !filepath.IsAbs(ws) || user == "" || filepath.Base(ws) != SanitizePathSegment(user) {
		return ""
	}
	if info, err := os.Lstat(ws); err != nil || !info.IsDir() {
		return ""
	}
	return ws
}

// --- Input ---

type sheetColumn struct{ name, kind string }

type sheetData struct {
	name    string
	columns []sheetColumn
	rows    [][]any // nil, string, int64, float64 or time.Time
}

func tooMany(what string, got, limit int) error {
	return fmt.Errorf("too many %s: %d, the limit is %d. Do not drop anything or send part of the data: "+
		"tell the user, and ask them to narrow the query", what, got, limit)
}

func tooLarge() string {
	return fmt.Sprintf("the content is larger than %d MB. Do not cut it: tell the user, and ask them to narrow the query", sheetMaxBytes>>20)
}

// parseSheets checks the whole input and returns the number of data rows. Any
// problem refuses the call, so nothing is ever dropped or altered unnoticed.
func parseSheets(arg any) ([]sheetData, int, error) {
	list, _ := arg.([]any)
	if len(list) == 0 {
		return nil, 0, errors.New("sheets is required: at least one sheet")
	}
	if len(list) > sheetMaxSheets {
		return nil, 0, tooMany("sheets", len(list), sheetMaxSheets)
	}

	// Sizes first, so an oversized request gets that answer and nothing else.
	rowTotal, cellTotal := 0, 0
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, 0, fmt.Errorf("sheet %d is not an object with name, columns and rows", i+1)
		}
		cols, _ := m["columns"].([]any)
		if len(cols) == 0 {
			return nil, 0, fmt.Errorf("sheet %d: columns is required", i+1)
		}
		if len(cols) > sheetMaxColumns {
			return nil, 0, tooMany("columns", len(cols), sheetMaxColumns)
		}
		rows, ok := m["rows"].([]any)
		if !ok {
			return nil, 0, fmt.Errorf("sheet %d: rows is required, use an empty list for no data", i+1)
		}
		rowTotal += len(rows)
		cellTotal += len(rows) * len(cols)
	}
	if rowTotal > sheetMaxRows {
		return nil, 0, tooMany("data rows", rowTotal, sheetMaxRows)
	}
	if cellTotal > sheetMaxCells {
		return nil, 0, tooMany("cells", cellTotal, sheetMaxCells)
	}

	size := 0
	sheets := make([]sheetData, 0, len(list))
	for _, item := range list {
		s, n, err := parseSheet(item.(map[string]any))
		if err != nil {
			return nil, 0, err
		}
		// The library compares names this way and would reuse the first sheet.
		if slices.ContainsFunc(sheets, func(o sheetData) bool { return strings.EqualFold(o.name, s.name) }) {
			return nil, 0, fmt.Errorf("sheet name %q is used twice", s.name)
		}
		if size += n; size > sheetMaxBytes {
			return nil, 0, errors.New(tooLarge())
		}
		sheets = append(sheets, s)
	}
	return sheets, rowTotal, nil
}

func parseSheet(m map[string]any) (sheetData, int, error) {
	var s sheetData
	s.name, _ = m["name"].(string)
	if err := checkSheetName(s.name); err != nil {
		return s, 0, err
	}
	size := len(s.name)
	for i, item := range m["columns"].([]any) {
		c, _ := item.(map[string]any)
		name, _ := c["name"].(string)
		kind, _ := c["kind"].(string)
		if strings.TrimSpace(name) == "" {
			return s, 0, fmt.Errorf("sheet %q: column %d has no name", s.name, i+1)
		}
		if err := checkText(name); err != nil {
			return s, 0, fmt.Errorf("sheet %q: name of column %d: %w", s.name, i+1, err)
		}
		switch kind {
		case "text", "number", "date", "datetime":
		default:
			return s, 0, fmt.Errorf("sheet %q: column %q needs a kind: text, number, date or datetime", s.name, shortName(name))
		}
		s.columns = append(s.columns, sheetColumn{name, kind})
		size += len(name)
	}
	for r, item := range m["rows"].([]any) {
		in, ok := item.([]any)
		if !ok || len(in) != len(s.columns) {
			return s, 0, fmt.Errorf("sheet %q: row %d has %d values, but there are %d columns", s.name, r+1, len(in), len(s.columns))
		}
		row := make([]any, len(in))
		for i, v := range in {
			cell, err := parseCell(v, s.columns[i].kind)
			if err != nil {
				return s, 0, fmt.Errorf("sheet %q, row %d, column %q: %w", s.name, r+1, shortName(s.columns[i].name), err)
			}
			if text, ok := cell.(string); ok {
				size += len(text)
			}
			row[i] = cell
		}
		s.rows = append(s.rows, row)
	}
	return s, size, nil
}

func checkSheetName(name string) error {
	switch {
	case strings.TrimSpace(name) == "":
		return errors.New("every sheet needs a sheet name")
	case utf16Len(name) > excelize.MaxSheetNameLength:
		return fmt.Errorf("sheet name %q is longer than %d characters", shortName(name), excelize.MaxSheetNameLength)
	case strings.EqualFold(name, "History"):
		return errors.New("sheet name History is reserved by Excel; use another name")
	case strings.ContainsFunc(name, unicode.IsControl):
		return errors.New("a sheet name may not contain line breaks, tabs or control characters")
	case strings.ContainsAny(name, `:\/?*[]`) || strings.HasPrefix(name, "'") || strings.HasSuffix(name, "'"):
		return fmt.Errorf(`sheet name %q may not contain : \ / ? * [ ] or start or end with '`, name)
	}
	if err := checkText(name); err != nil {
		return fmt.Errorf("sheet name: %w", err)
	}
	return nil
}

// shortName keeps a refusal short however long the name sent in was.
func shortName(name string) string {
	if r := []rune(name); len(r) > 40 {
		return string(r[:40]) + "..."
	}
	return name
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// checkText refuses what the file format cannot hold unchanged.
func checkText(s string) error {
	if n := utf16Len(s); n > sheetMaxCellChars {
		return fmt.Errorf("the text has %d characters, a cell holds at most %d", n, sheetMaxCellChars)
	}
	if !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool {
		return (r < 0x20 && r != '\n' && r != '\t' && r != '\r') || r == 0xFFFE || r == 0xFFFF
	}) {
		return errors.New("the text contains control characters or broken characters")
	}
	return nil
}

var errTooManyDigits = fmt.Errorf("the number has more than %d digits and Excel would change it. "+
	"If it is a calculated result, such as an average, round it and send it again. "+
	"If it is a code, document number or account number, send it as a string in a text column", sheetMaxDigits)

var plainNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

// parseCell converts one value according to its column's declared kind. It never
// guesses: a value that does not fit is an error.
func parseCell(v any, kind string) (any, error) {
	var s string
	switch val := v.(type) {
	case nil:
		return nil, nil
	case string:
		s = val
	case json.Number:
		s = val.String()
	case float64:
		// Past 15 digits, or past the whole numbers float64 can tell apart, the
		// number may already differ from the one sent.
		s = strconv.FormatFloat(val, 'f', -1, 64)
		if significantDigits(s) > sheetMaxDigits || math.Abs(val) >= 1<<53 {
			return nil, errTooManyDigits
		}
	case bool:
		return nil, errors.New("true and false are not accepted; use an empty string for an empty cell, or the words to show")
	default:
		return nil, errors.New("the value must be a string")
	}
	if s == "" {
		return nil, nil
	}
	switch kind {
	case "number":
		return parseNumber(s)
	case "date":
		return parseTime(s, "YYYY-MM-DD", "2006-01-02")
	case "datetime":
		return parseTime(s, "YYYY-MM-DD HH:MM[:SS] without a time zone",
			"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02T15:04")
	default:
		return s, checkText(s)
	}
}

func parseNumber(s string) (any, error) {
	if !plainNumber.MatchString(s) {
		if strings.Trim(s, "0123456789") == "" {
			return nil, errors.New("the value starts with 0; codes belong in a text column")
		}
		return nil, errors.New("not a plain number such as 1234.5")
	}
	if significantDigits(s) > sheetMaxDigits {
		return nil, errTooManyDigits
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil, errors.New("the number is out of range; use a text column")
	}
	// Below this, float64 loses digits and Excel stores zero.
	if math.Abs(f) < 0x1p-1022 && strings.ContainsAny(s, "123456789") {
		return nil, errors.New("the number is too small for Excel, which would change it; use a text column")
	}
	return f, nil
}

// significantDigits counts the digits of a plain number that a cell must keep.
// Zeros at either end only place the point.
func significantDigits(s string) int {
	return len(strings.Trim(strings.Replace(strings.TrimPrefix(s, "-"), ".", "", 1), "0"))
}

func parseTime(s, want string, layouts ...string) (any, error) {
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			// Go accepts a fraction the layout does not name; Excel would round it.
			if strings.ContainsAny(s, ".,") {
				return nil, errors.New("the time has a part of a second, which the file would not keep; send whole seconds, or use a text column")
			}
			if t.Year() < 1900 {
				return nil, errors.New("Excel has no dates before 1900; use a text column")
			}
			return t, nil
		}
	}
	return nil, fmt.Errorf("not a real date in the form %s", want)
}

// --- Output ---

// renderSheets builds the file in memory. Text goes in as inline strings and no
// formula is ever set, so text that looks like one stays text.
func renderSheets(sheets []sheetData) ([]byte, error) {
	f := excelize.NewFile()
	defer f.Close()

	bold, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	if err != nil {
		return nil, err
	}
	styles := map[string]int{}
	for kind, format := range map[string]string{"date": "yyyy-mm-dd", "datetime": "yyyy-mm-dd hh:mm:ss"} {
		if styles[kind], err = f.NewStyle(&excelize.Style{CustomNumFmt: &format}); err != nil {
			return nil, err
		}
	}
	for i, s := range sheets {
		if i == 0 {
			err = f.SetSheetName(f.GetSheetName(0), s.name)
		} else {
			_, err = f.NewSheet(s.name)
		}
		if err != nil {
			return nil, err
		}
		if err := renderSheet(f, s, bold, styles); err != nil {
			return nil, err
		}
	}
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func renderSheet(f *excelize.File, s sheetData, bold int, styles map[string]int) error {
	sw, err := f.NewStreamWriter(s.name)
	if err != nil {
		return err
	}
	// Widths and panes must be set before the first row.
	for i, width := range columnWidths(s) {
		if err := sw.SetColWidth(i+1, i+1, width); err != nil {
			return err
		}
	}
	if err := sw.SetPanes(&excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"}); err != nil {
		return err
	}
	head := make([]any, len(s.columns))
	for i, c := range s.columns {
		head[i] = excelize.Cell{StyleID: bold, Value: c.name}
	}
	if err := sw.SetRow("A1", head); err != nil {
		return err
	}
	for r, row := range s.rows {
		out := make([]any, len(row))
		for i, v := range row {
			if v != nil {
				out[i] = excelize.Cell{StyleID: styles[s.columns[i].kind], Value: v}
			}
		}
		if err := sw.SetRow("A"+strconv.Itoa(r+2), out); err != nil {
			return err
		}
	}
	return sw.Flush()
}

// columnWidths fits each column to its longest line, within bounds.
func columnWidths(s sheetData) []float64 {
	widths := make([]float64, len(s.columns))
	for i, c := range s.columns {
		longest := textWidth(c.name)
		for _, row := range s.rows {
			switch v := row[i].(type) {
			case nil:
			case time.Time:
				longest = max(longest, map[string]int{"date": 10, "datetime": 19}[c.kind])
			default:
				longest = max(longest, textWidth(fmt.Sprint(v)))
			}
		}
		widths[i] = float64(min(max(longest+2, 8), 60))
	}
	return widths
}

// textWidth counts East Asian characters as two columns.
func textWidth(s string) int {
	longest := 0
	for line := range strings.SplitSeq(s, "\n") {
		n := 0
		for _, r := range line {
			n++
			if r >= 0x1100 {
				n++
			}
		}
		longest = max(longest, n)
	}
	return longest
}

// spreadsheetStem cleans a requested file name down to one path element without
// extension, or "" if nothing is left. White space becomes "_" because the
// message tool ends a MEDIA: path at the first blank.
func spreadsheetStem(name string) string {
	if ext := filepath.Ext(name); strings.EqualFold(ext, ".xlsx") {
		name = strings.TrimSuffix(name, ext)
	}
	name = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r), strings.ContainsRune(`/\:*?"<>|`, r):
			return '_'
		case r == utf8.RuneError, unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, name)
	name = strings.Trim(name, "._")
	// File systems allow 255 bytes; leave room for a number and the extension.
	for len(name) > 200 {
		_, n := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-n]
	}
	return name
}

// writeNewFile stores data under a name that does not exist yet and returns that
// name. The directory is opened as a root and the file is created exclusively,
// so neither an existing file nor a link, live or dangling, is ever written to.
func writeNewFile(dir, stem string, data []byte) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	for i := 1; i <= 1000; i++ {
		name := stem + ".xlsx"
		if i > 1 {
			name = fmt.Sprintf("%s_%d.xlsx", stem, i)
		}
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.Write(data)
		if err = errors.Join(err, f.Close()); err != nil {
			_ = root.Remove(name)
			return "", err
		}
		return name, nil
	}
	return "", errors.New("too many files with this name")
}
