package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

const (
	sheetDMKey    = "agent:helper:chat:direct:u-1"
	sheetGroupKey = "agent:helper:chat:group:g-1"
	openSettings  = `{"allowed_conversations":"direct_and_group"}`
)

type fakeToolSettings struct {
	store.BuiltinToolStore
	raw string
	err error
}

func (f *fakeToolSettings) GetSettings(context.Context, string) (json.RawMessage, error) {
	return json.RawMessage(f.raw), f.err
}

type fakeTenantToolSettings struct {
	store.BuiltinToolTenantConfigStore
	raw string
	err error
}

func (f *fakeTenantToolSettings) GetSettings(context.Context, uuid.UUID, string) (json.RawMessage, error) {
	if f.raw == "" {
		return nil, f.err
	}
	return json.RawMessage(f.raw), f.err
}

type fakeWriterPerm struct {
	store.ConfigPermissionStore
	allow bool
}

func (f fakeWriterPerm) CheckPermission(context.Context, uuid.UUID, string, string, string) (bool, error) {
	return f.allow, nil
}

// sheetCtx builds the context of a run for user, in a workspace of its own.
func sheetCtx(t *testing.T, sessionKey, peerKind, user string) (context.Context, string) {
	t.Helper()
	ws := filepath.Join(t.TempDir(), SanitizePathSegment(user))
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := store.WithUserID(context.Background(), user)
	ctx = store.WithTenantID(ctx, uuid.New())
	ctx = store.WithAgentID(ctx, uuid.New())
	ctx = store.WithSenderID(ctx, "sender-1")
	ctx = WithToolWorkspace(ctx, ws)
	ctx = WithToolSessionKey(ctx, sessionKey)
	ctx = WithToolPeerKind(ctx, peerKind)
	return ctx, ws
}

func sheetTool(settings string) *CreateSpreadsheetTool {
	return NewCreateSpreadsheetTool(&fakeToolSettings{raw: settings}, &fakeTenantToolSettings{}, fakeWriterPerm{allow: true})
}

func col(name, kind string) any { return map[string]any{"name": name, "kind": kind} }

func sheet(name string, cols []any, rows ...any) map[string]any {
	if rows == nil {
		rows = []any{}
	}
	return map[string]any{"name": name, "columns": cols, "rows": rows}
}

func sheetArgs(file string, sheets ...any) map[string]any {
	return map[string]any{"filename": file, "sheets": sheets}
}

func simpleArgs(file string) map[string]any {
	return sheetArgs(file, sheet("S", []any{col("A", "text")}, []any{"x"}))
}

func onlyFile(t *testing.T, ws string) string {
	t.Helper()
	entries, err := os.ReadDir(ws)
	if err != nil || len(entries) != 1 {
		t.Fatalf("want exactly one file, got %v (%v)", entries, err)
	}
	return filepath.Join(ws, entries[0].Name())
}

func wantNoFile(t *testing.T, ws string) {
	t.Helper()
	if entries, _ := os.ReadDir(ws); len(entries) != 0 {
		t.Fatalf("nothing may be written, found %v", entries)
	}
}

func wantRefused(t *testing.T, res *Result, parts ...string) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("want a refusal, got: %s", res.ForLLM)
	}
	for _, p := range parts {
		if !strings.Contains(res.ForLLM, p) {
			t.Errorf("refusal lacks %q: %s", p, res.ForLLM)
		}
	}
}

func openSheet(t *testing.T, path string) *excelize.File {
	t.Helper()
	f, err := excelize.OpenFile(path)
	if err != nil {
		t.Fatalf("the file does not open: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func rawCell(t *testing.T, f *excelize.File, sheet, cell string) (string, excelize.CellType) {
	t.Helper()
	v, err := f.GetCellValue(sheet, cell, excelize.Options{RawCellValue: true})
	if err != nil {
		t.Fatal(err)
	}
	typ, err := f.GetCellType(sheet, cell)
	if err != nil {
		t.Fatal(err)
	}
	return v, typ
}

func TestCreateSpreadsheet_ContentAndTypes(t *testing.T) {
	ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
	long := strings.Repeat("9", 20)
	res := sheetTool("").Execute(ctx, sheetArgs("工時統計.xlsx",
		sheet("明細", []any{col("編號", "text"), col("數量", "number"), col("日期", "date"), col("時間", "datetime"), col("備註", "text")},
			[]any{"00123", "1234.5", "2026-01-31", "2026-01-31 08:30:00", "第一行\n第二行 <&>"},
			[]any{long, float64(-7), "2026-02-28", "2026-02-28T17:05", " 前後空白 "},
			[]any{"", nil, "", nil, ""}),
		sheet("合計", []any{col("總數", "number")}, []any{"12"}),
	))
	if res.IsError {
		t.Fatalf("refused: %s", res.ForLLM)
	}
	if !strings.Contains(res.ForLLM, "工時統計.xlsx") || strings.Contains(res.ForLLM, ws) || strings.Contains(res.ForLLM, filepath.Dir(ws)) {
		t.Fatalf("answer must name the relative file only: %s", res.ForLLM)
	}
	if len(res.Media) != 0 {
		t.Fatal("the tool must not deliver the file itself")
	}
	path := onlyFile(t, ws)
	if filepath.Base(path) != "工時統計.xlsx" {
		t.Fatalf("file name %q", filepath.Base(path))
	}

	f := openSheet(t, path)
	if got := f.GetSheetList(); len(got) != 2 || got[0] != "明細" || got[1] != "合計" {
		t.Fatalf("sheets %v", got)
	}
	for cell, want := range map[string]string{
		"A1": "編號", "E1": "備註", "A2": "00123", "A3": long, "E2": "第一行\n第二行 <&>", "E3": " 前後空白 ",
	} {
		v, typ := rawCell(t, f, "明細", cell)
		if v != want || typ != excelize.CellTypeInlineString {
			t.Errorf("%s = %q type %v, want text %q", cell, v, typ, want)
		}
	}
	// Numbers and dates are stored without a text type.
	for cell, want := range map[string]string{"B2": "1234.5", "B3": "-7", "C2": "46053"} {
		v, typ := rawCell(t, f, "明細", cell)
		if v != want || (typ != excelize.CellTypeUnset && typ != excelize.CellTypeNumber) {
			t.Errorf("%s = %q type %v, want number %q", cell, v, typ, want)
		}
	}
	for cell, want := range map[string]string{"C2": "2026-01-31", "C3": "2026-02-28", "D2": "2026-01-31 08:30:00", "D3": "2026-02-28 17:05:00"} {
		if v, _ := f.GetCellValue("明細", cell); v != want {
			t.Errorf("%s shows %q, want %q", cell, v, want)
		}
	}
	for _, cell := range []string{"A4", "B4", "C4", "D4", "E4"} {
		if v, _ := rawCell(t, f, "明細", cell); v != "" {
			t.Errorf("%s = %q, want empty", cell, v)
		}
	}
	if v, _ := rawCell(t, f, "合計", "A2"); v != "12" {
		t.Errorf("second sheet A2 = %q", v)
	}
}

func TestCreateSpreadsheet_Layout(t *testing.T) {
	ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
	res := sheetTool("").Execute(ctx, sheetArgs("a", sheet("S",
		[]any{col("A", "text"), col("B", "text"), col("C", "text")},
		[]any{"x", "專案名稱專案名稱專案名稱", strings.Repeat("長", 500)})))
	if res.IsError {
		t.Fatal(res.ForLLM)
	}
	f := openSheet(t, onlyFile(t, ws))
	id, _ := f.GetCellStyle("S", "A1")
	if st, err := f.GetStyle(id); err != nil || st.Font == nil || !st.Font.Bold {
		t.Errorf("header is not bold: %+v %v", st, err)
	}
	if p, err := f.GetPanes("S"); err != nil || !p.Freeze || p.YSplit != 1 || p.TopLeftCell != "A2" {
		t.Errorf("header is not frozen: %+v %v", p, err)
	}
	a, _ := f.GetColWidth("S", "A")
	b, _ := f.GetColWidth("S", "B")
	c, _ := f.GetColWidth("S", "C")
	if a < 8 || b < 24 || b <= a || c != 60 {
		t.Errorf("widths %v %v %v", a, b, c)
	}
}

func TestCreateSpreadsheet_NeverWritesFormulas(t *testing.T) {
	ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
	values := []string{"=1+1", "+1", "-5", "@SUM(A1)", `=HYPERLINK("http://example.com","x")`, "\t=1"}
	var cols, row []any
	for _, v := range values {
		cols = append(cols, col(v, "text"))
		row = append(row, v)
	}
	res := sheetTool("").Execute(ctx, sheetArgs("f", sheet("S", cols, row)))
	if res.IsError {
		t.Fatal(res.ForLLM)
	}
	f := openSheet(t, onlyFile(t, ws))
	for i, want := range values {
		for _, r := range []int{1, 2} {
			cell, _ := excelize.CoordinatesToCellName(i+1, r)
			v, typ := rawCell(t, f, "S", cell)
			formula, err := f.GetCellFormula("S", cell)
			if v != want || typ != excelize.CellTypeInlineString || formula != "" || err != nil {
				t.Errorf("%s = %q type %v formula %q (%v), want text %q", cell, v, typ, formula, err, want)
			}
		}
	}
}

func TestCreateSpreadsheet_RefusesWrongValues(t *testing.T) {
	cases := []struct {
		name, kind string
		value      any
		want       string
	}{
		{"leading zero", "number", "00123", "text"},
		{"16 digits", "number", "1234567890123456", "text"},
		{"16 digits sent as a number", "number", float64(1234567890123456), "text"},
		{"17 digits with decimals sent as a number", "number", 123456789012345.67, "text"},
		{"17 digits with decimals sent as a number to text", "text", 123456789012345.67, "string"},
		// 100000000000000001 arrives as this; the last digit is already gone.
		{"whole number too long to arrive intact", "number", float64(100000000000000000), "as a string"},
		{"too small to store", "number", "0." + strings.Repeat("0", 400) + "1", "text"},
		{"stored only roughly", "number", "0." + strings.Repeat("0", 319) + "123456789", "text"},
		{"thousands separator", "number", "1,234", "number"},
		{"exponent", "number", "1e5", "number"},
		{"word", "number", "abc", "number"},
		{"hex", "number", "0x10", "number"},
		{"date style", "date", "2026/01/31", "YYYY-MM-DD"},
		{"not a real date", "date", "2026-02-30", "YYYY-MM-DD"},
		{"before 1900", "date", "1899-12-31", "1900"},
		{"time with zone", "datetime", "2026-01-31T08:30:00Z", "YYYY-MM-DD HH:MM"},
		{"part of a second", "datetime", "2026-01-31 08:30:00.999999", "whole seconds"},
		{"part of a second past the last date", "datetime", "9999-12-31T23:59:59.9999999", "whole seconds"},
		{"part of a second after a comma", "datetime", "2026-01-31 08:30:00,5", "whole seconds"},
		{"part of a second too small to keep", "datetime", "2026-01-31 08:30:00.0000000001", "whole seconds"},
		{"false for empty", "text", false, "empty string"},
		{"nested value", "text", []any{"a"}, "string"},
		{"control character", "text", "a\x00b", "control"},
		{"broken text", "text", "a\xff", "control"},
		{"long text", "text", strings.Repeat("x", 32768), "32767"},
		{"number with long digits sent to text", "text", float64(1e20), "string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
			ok := map[string]string{"number": "1", "date": "2026-01-01", "datetime": "2026-01-01 00:00", "text": "x"}[tc.kind]
			res := sheetTool("").Execute(ctx, sheetArgs("f", sheet("Data", []any{col("Col", tc.kind)}, []any{ok}, []any{tc.value})))
			wantRefused(t, res, tc.want, `"Data"`, "row 2", `"Col"`)
			wantNoFile(t, ws)
		})
	}
}

// A calculated result often has more digits than Excel keeps. The refusal must
// say how to go on for a result and for a code, and following it must work.
func TestCreateSpreadsheet_TooManyDigitsSaysWhatToDo(t *testing.T) {
	ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
	send := func(v any, kind string) *Result {
		return sheetTool("").Execute(ctx, sheetArgs("f", sheet("Data", []any{col("Average", kind)}, []any{v})))
	}
	for _, tc := range []struct {
		value any
		kind  string
	}{
		{"33.333333333333336", "number"},
		{33.333333333333336, "number"},
		{33.333333333333336, "text"},
	} {
		wantRefused(t, send(tc.value, tc.kind), "15 digits", "average", "round it", "account number", "as a string in a text column", `"Average"`, "row 1")
	}
	wantNoFile(t, ws)
	for _, tc := range []struct{ value, kind string }{{"33.33", "number"}, {"1234567890123456", "text"}} {
		if res := send(tc.value, tc.kind); res.IsError {
			t.Errorf("following the advice failed: %s", res.ForLLM)
		}
	}
}

func TestCreateSpreadsheet_RefusesBadShape(t *testing.T) {
	a := []any{col("A", "text")}
	cases := map[string]struct {
		args map[string]any
		want string
	}{
		"no filename":       {simpleArgs(""), "filename"},
		"only dots":         {simpleArgs("../.."), "filename"},
		"no sheets":         {sheetArgs("f"), "sheets"},
		"no columns":        {sheetArgs("f", sheet("S", []any{})), "columns"},
		"unknown kind":      {sheetArgs("f", sheet("S", []any{col("A", "money")})), "kind"},
		"missing kind":      {sheetArgs("f", sheet("S", []any{map[string]any{"name": "A"}})), "kind"},
		"blank column":      {sheetArgs("f", sheet("S", []any{col(" ", "text")})), "name"},
		"short row":         {sheetArgs("f", sheet("S", []any{col("A", "text"), col("B", "text")}, []any{"1", "2"}, []any{"1"})), "row 2"},
		"long row":          {sheetArgs("f", sheet("S", a, []any{"1", "2"})), "row 1"},
		"rows missing":      {sheetArgs("f", map[string]any{"name": "S", "columns": a}), "rows"},
		"duplicate sheets":  {sheetArgs("f", sheet("Abc", a), sheet("aBC", a)), "twice"},
		"sigma sheets":      {sheetArgs("f", sheet("σ", a), sheet("ς", a)), "twice"},
		"long s sheets":     {sheetArgs("f", sheet("s", a), sheet("ſ", a)), "twice"},
		"reserved name":     {sheetArgs("f", sheet("history", a)), "History"},
		"two line name":     {sheetArgs("f", sheet("a\nb", a)), "sheet name"},
		"long sheet name":   {sheetArgs("f", sheet(strings.Repeat("名", 32), a)), "31"},
		"sheet name slash":  {sheetArgs("f", sheet("a/b", a)), "sheet name"},
		"empty sheet name":  {sheetArgs("f", sheet("", a)), "sheet name"},
		"sheet is a string": {sheetArgs("f", "x"), "sheet 1"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
			wantRefused(t, sheetTool("").Execute(ctx, tc.args), tc.want)
			wantNoFile(t, ws)
		})
	}
}

// The registry masks whatever looks like a secret in a tool's answer. The name
// the assistant has to send must come through that unchanged.
func TestCreateSpreadsheet_NameSurvivesMasking(t *testing.T) {
	AddDynamicScrubValues("203.0.113.77")
	t.Cleanup(ResetDynamicScrubValues)
	for _, name := range []string{
		"sk-" + strings.Repeat("a1", 15),
		"token=abcdefgh",
		"token=a", // a match only with the extension and a number behind it
		"API_KEY=monthly",
		strings.Repeat("ab", 40),
		"203.0.113.77",
	} {
		ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
		reg := NewRegistry()
		reg.Register(sheetTool(""))
		for range 2 { // the second file gets a number
			res := reg.Execute(ctx, createSpreadsheetName, simpleArgs(name))
			if res.IsError {
				t.Fatalf("%s: %s", name, res.ForLLM)
			}
			_, rest, _ := strings.Cut(res.ForLLM, "MEDIA:")
			file, _, _ := strings.Cut(rest, ".xlsx")
			if info, err := os.Stat(filepath.Join(ws, file+".xlsx")); err != nil || !info.Mode().IsRegular() {
				t.Errorf("%s: the answer names no file that exists: %s", name, res.ForLLM)
			}
			if !strings.Contains(res.ForLLM, "looked like a password or key") {
				t.Errorf("%s: the new name is not explained: %s", name, res.ForLLM)
			}
		}
	}
	ctx, _ := sheetCtx(t, sheetDMKey, "direct", "u-1")
	if res := sheetTool("").Execute(ctx, simpleArgs("銷售")); !strings.Contains(res.ForLLM, "銷售.xlsx") || strings.Contains(res.ForLLM, "looked like") {
		t.Errorf("an ordinary name was changed: %s", res.ForLLM)
	}
}

// A MEDIA: line in the final answer is removed without sending the file, and
// command line engines tend to reach for their own commands.
func TestCreateSpreadsheet_SaysHowToSend(t *testing.T) {
	ctx, _ := sheetCtx(t, sheetDMKey, "direct", "u-1")
	answer := sheetTool("").Execute(ctx, simpleArgs("f")).ForLLM
	for name, text := range map[string]string{"description": sheetTool("").Description(), "answer": answer} {
		for _, want := range []string{"message tool", "MEDIA:", "not in your final answer", "commands"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q: %s", name, want, text)
			}
		}
	}
}

// Every number that is accepted reads back as the same number.
func TestCreateSpreadsheet_NumbersAreNeverChanged(t *testing.T) {
	values := []any{"123456789012.345", "0.000001", "-0.1", "999999999999999", "1.10", "0.0000000123456789", 0.1, 1234567.89, float64(-3),
		"1000000000000000", "-1234567890123450", "123456789012345000000000", float64(1000000000000000)}
	want := []float64{123456789012.345, 0.000001, -0.1, 999999999999999, 1.1, 0.0000000123456789, 0.1, 1234567.89, -3,
		1000000000000000, -1234567890123450, 123456789012345000000000, 1000000000000000}
	ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
	var rows []any
	for _, v := range values {
		rows = append(rows, []any{v})
	}
	if res := sheetTool("").Execute(ctx, sheetArgs("f", sheet("S", []any{col("A", "number")}, rows...))); res.IsError {
		t.Fatal(res.ForLLM)
	}
	f := openSheet(t, onlyFile(t, ws))
	for i := range want {
		raw, _ := rawCell(t, f, "S", fmt.Sprintf("A%d", i+2))
		if got, err := strconv.ParseFloat(raw, 64); err != nil || got != want[i] {
			t.Errorf("%v became %q", values[i], raw)
		}
	}
}

// Refusals quote names the caller sent; they must not send megabytes back.
func TestCreateSpreadsheet_RefusalsStayShort(t *testing.T) {
	long := strings.Repeat("長", 1<<18)
	for name, args := range map[string]map[string]any{
		"sheet name":      sheetArgs("f", sheet(long, []any{col("A", "text")})),
		"bad sheet name":  sheetArgs("f", sheet("/"+long, []any{col("A", "text")})),
		"column, no kind": sheetArgs("f", sheet("S", []any{col(long[:30000], "")})),
		"column, value":   sheetArgs("f", sheet("S", []any{col(long[:30000], "number")}, []any{"x"})),
	} {
		ctx, _ := sheetCtx(t, sheetDMKey, "direct", "u-1")
		res := sheetTool("").Execute(ctx, args)
		if !res.IsError || len(res.ForLLM) > 1000 {
			t.Errorf("%s: refused=%v with %d bytes", name, res.IsError, len(res.ForLLM))
		}
	}
}

func gridSheet(name string, rows, cols int, value string) map[string]any {
	var c, r []any
	for i := range cols {
		c = append(c, col(fmt.Sprintf("c%d", i), "text"))
	}
	for range rows {
		row := make([]any, cols)
		for i := range row {
			row[i] = value
		}
		r = append(r, row)
	}
	return sheet(name, c, r...)
}

func TestCreateSpreadsheet_Limits(t *testing.T) {
	var eleven []any
	for i := range 11 {
		eleven = append(eleven, gridSheet(fmt.Sprintf("s%d", i), 1, 1, "x"))
	}
	over := map[string]struct {
		sheets []any
		want   []string
	}{
		"rows over all sheets": {[]any{gridSheet("a", 300, 1, "x"), gridSheet("b", 201, 1, "x")}, []string{"501", "500", "Do not"}},
		"columns":              {[]any{gridSheet("a", 1, 31, "x")}, []string{"31", "30"}},
		"cells":                {[]any{gridSheet("a", 400, 26, "x")}, []string{"10400", "10000"}},
		"sheets":               {eleven, []string{"11", "10"}},
		"content size":         {[]any{gridSheet("a", 200, 1, strings.Repeat("x", 30000))}, []string{"5 MB"}},
	}
	for name, tc := range over {
		t.Run(name, func(t *testing.T) {
			ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
			wantRefused(t, sheetTool("").Execute(ctx, sheetArgs("f", tc.sheets...)), tc.want...)
			wantNoFile(t, ws)
		})
	}

	t.Run("exactly at the limit nothing is dropped", func(t *testing.T) {
		ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
		res := sheetTool("").Execute(ctx, sheetArgs("f", gridSheet("a", 500, 20, "x")))
		if res.IsError {
			t.Fatal(res.ForLLM)
		}
		rows, err := openSheet(t, onlyFile(t, ws)).GetRows("a")
		if err != nil || len(rows) != 501 || len(rows[500]) != 20 {
			t.Fatalf("rows %d (%v)", len(rows), err)
		}
	})
}

func TestCreateSpreadsheet_FileNameStaysInside(t *testing.T) {
	for _, name := range []string{"../../evil.xlsx", "/etc/evil", `..\..\evil`, "sub/dir/evil.xlsx", ".hidden", "a\x00b\nc", "with space", strings.Repeat("長", 300)} {
		t.Run(name, func(t *testing.T) {
			ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
			res := sheetTool("").Execute(ctx, simpleArgs(name))
			if res.IsError {
				t.Fatal(res.ForLLM)
			}
			base := filepath.Base(onlyFile(t, ws))
			if strings.HasPrefix(base, ".") || strings.ContainsAny(base, " \x00\n\\/") || !strings.HasSuffix(base, ".xlsx") || len(base) > 255 {
				t.Errorf("file name %q", base)
			}
			if outside, _ := os.ReadDir(filepath.Dir(ws)); len(outside) != 1 {
				t.Errorf("something was written outside: %v", outside)
			}
			if !strings.Contains(res.ForLLM, base) {
				t.Errorf("answer does not name %q: %s", base, res.ForLLM)
			}
		})
	}
}

func TestCreateSpreadsheet_NeverOverwrites(t *testing.T) {
	ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
	outside := filepath.Join(filepath.Dir(ws), "outside.txt")
	for path, content := range map[string]string{outside: "keep", filepath.Join(ws, "r.xlsx"): "old"} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A live link and a dangling one, both leading outside.
	for link, target := range map[string]string{"r_2.xlsx": outside, "r_3.xlsx": filepath.Join(filepath.Dir(ws), "new.txt")} {
		if err := os.Symlink(target, filepath.Join(ws, link)); err != nil {
			t.Skip("no symlinks here")
		}
	}
	res := sheetTool("").Execute(ctx, simpleArgs("r.xlsx"))
	if res.IsError || !strings.Contains(res.ForLLM, "r_4.xlsx") {
		t.Fatalf("want r_4.xlsx: %s", res.ForLLM)
	}
	openSheet(t, filepath.Join(ws, "r_4.xlsx"))
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Error("the link target was changed")
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "r.xlsx")); string(b) != "old" {
		t.Error("the existing file was changed")
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(ws), "new.txt")); err == nil {
		t.Error("a dangling link was followed")
	}
}

func TestCreateSpreadsheet_NeedsOwnDirectory(t *testing.T) {
	for _, tc := range []string{"shared", "unset"} {
		t.Run(tc, func(t *testing.T) {
			ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
			if tc == "shared" {
				ctx, ws = WithToolWorkspace(ctx, filepath.Dir(ws)), filepath.Dir(ws)
			} else {
				ctx = WithToolWorkspace(ctx, "")
			}
			before, _ := os.ReadDir(ws)
			res := sheetTool("").Execute(ctx, simpleArgs("f"))
			wantRefused(t, res, "own working directory")
			if after, _ := os.ReadDir(ws); len(after) != len(before) {
				t.Fatal("a file was written")
			}
			if strings.Contains(res.ForLLM, ws) {
				t.Fatalf("host path in the answer: %s", res.ForLLM)
			}
		})
	}
}

func TestCreateSpreadsheet_ConversationKinds(t *testing.T) {
	const group = "group:chat:g-1"
	cases := []struct {
		name, key, peer, user string
		byDefault, whenOpen   bool
	}{
		{"private chat", sheetDMKey, "direct", "u-1", true, true},
		{"private chat thread", sheetDMKey + ":thread:7", "direct", "u-1", true, true},
		{"group", sheetGroupKey, "group", group, false, true},
		{"group topic", sheetGroupKey + ":topic:9", "group", group, false, true},
		{"schedule made in a private chat", "agent:helper:cron:job-1", "direct", "u-1", false, true},
		{"schedule made in a group", "agent:helper:cron:job-1", "group", group, false, true},
		{"heartbeat", "agent:helper:heartbeat", "direct", "u-1", false, true},
		{"no session", "", "direct", "u-1", false, false},
		{"no peer kind", sheetDMKey, "", "u-1", false, false},
		{"group key, direct peer", sheetGroupKey, "direct", group, false, false},
		{"direct key, group peer", sheetDMKey, "group", "u-1", false, false},
		{"direct key, group user", sheetDMKey, "direct", group, false, false},
		{"subagent", "agent:helper:subagent:x", "direct", "u-1", false, false},
		{"team task", "agent:helper:team:t-1:u-1", "direct", "u-1", false, false},
		{"unknown key", "agent:helper:main", "direct", "u-1", false, false},
	}
	for _, tc := range cases {
		for _, open := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/open=%v", tc.name, open), func(t *testing.T) {
				ctx, ws := sheetCtx(t, tc.key, tc.peer, tc.user)
				settings, want := `{"allowed_conversations":"direct"}`, tc.byDefault
				if open {
					settings, want = openSettings, tc.whenOpen
				}
				res := sheetTool(settings).Execute(ctx, simpleArgs("f"))
				if want {
					if res.IsError {
						t.Fatalf("refused: %s", res.ForLLM)
					}
					onlyFile(t, ws)
					return
				}
				if tc.whenOpen {
					wantRefused(t, res, "ask for this file in a private chat", "Do not paste")
				} else {
					// The user may already be in a private chat: say what is wrong.
					wantRefused(t, res, "cannot tell whether", "Do not paste")
				}
				wantNoFile(t, ws)
			})
		}
	}
}

func TestCreateSpreadsheet_GroupSettingFailsClosed(t *testing.T) {
	boom := errors.New("database is down")
	noTenant := func(ctx context.Context) context.Context { return store.WithTenantID(ctx, uuid.Nil) }
	cases := []struct {
		name   string
		global store.BuiltinToolStore
		tenant store.BuiltinToolTenantConfigStore
		ctx    func(context.Context) context.Context
		want   bool
	}{
		{"nothing stored", &fakeToolSettings{}, &fakeTenantToolSettings{}, nil, false},
		{"empty object", &fakeToolSettings{raw: `{}`}, &fakeTenantToolSettings{}, nil, false},
		{"not JSON", &fakeToolSettings{raw: `{`}, &fakeTenantToolSettings{}, nil, false},
		{"unknown value", &fakeToolSettings{raw: `{"allowed_conversations":"all"}`}, &fakeTenantToolSettings{}, nil, false},
		{"global read fails", &fakeToolSettings{raw: openSettings, err: boom}, &fakeTenantToolSettings{}, nil, false},
		{"tenant read fails", &fakeToolSettings{raw: openSettings}, &fakeTenantToolSettings{err: boom}, nil, false},
		{"tenant closes it", &fakeToolSettings{raw: openSettings}, &fakeTenantToolSettings{raw: `{"allowed_conversations":"direct"}`}, nil, false},
		{"tenant opens it", &fakeToolSettings{}, &fakeTenantToolSettings{raw: openSettings}, nil, true},
		{"tenant unknown", &fakeToolSettings{raw: openSettings}, &fakeTenantToolSettings{}, noTenant, false},
		{"no stores", nil, nil, nil, false},
		{"open", &fakeToolSettings{raw: openSettings}, &fakeTenantToolSettings{}, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := sheetCtx(t, sheetGroupKey, "group", "group:chat:g-1")
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			res := NewCreateSpreadsheetTool(tc.global, tc.tenant, nil).Execute(ctx, simpleArgs("f"))
			if res.IsError == tc.want {
				t.Fatalf("allowed=%v, want %v: %s", !res.IsError, tc.want, res.ForLLM)
			}
		})
	}
}

// A setting change applies to the next call, without a restart.
func TestCreateSpreadsheet_SettingIsReadEachTime(t *testing.T) {
	ctx, _ := sheetCtx(t, sheetGroupKey, "group", "group:chat:g-1")
	global := &fakeToolSettings{}
	tool := NewCreateSpreadsheetTool(global, &fakeTenantToolSettings{}, nil)
	wantRefused(t, tool.Execute(ctx, simpleArgs("f")))
	global.raw = openSettings
	if res := tool.Execute(ctx, simpleArgs("f")); res.IsError {
		t.Fatalf("still refused: %s", res.ForLLM)
	}
}

func TestCreateSpreadsheet_GroupNeedsWriterPermission(t *testing.T) {
	ctx, ws := sheetCtx(t, sheetGroupKey, "group", "group:chat:g-1")
	tool := NewCreateSpreadsheetTool(&fakeToolSettings{raw: openSettings}, nil, fakeWriterPerm{allow: false})
	wantRefused(t, tool.Execute(ctx, simpleArgs("f")), "permission denied")
	wantNoFile(t, ws)
}

func TestCreateSpreadsheet_RefusesDelegationRun(t *testing.T) {
	ctx, ws := sheetCtx(t, sheetDMKey, "direct", "u-1")
	ctx = WithDelegationArtifactInputs(WithDelegationID(ctx, "d-1"), "/inputs")
	wantRefused(t, sheetTool("").Execute(ctx, simpleArgs("f")))
	wantNoFile(t, ws)
}

// Every provider rewrites tool schemas its own way; cells must stay plain strings
// and columns must keep their kinds in all of them.
func TestCreateSpreadsheet_SchemaSurvivesProviders(t *testing.T) {
	for _, provider := range []string{"anthropic", "gemini", "openai", "xai", "openrouter"} {
		raw, err := json.Marshal(providers.CleanSchemaForProvider(provider, sheetTool("").Parameters()))
		if err != nil {
			t.Fatal(err)
		}
		type node struct {
			Type       string
			Items      *node
			Enum       []string
			Properties map[string]*node
		}
		var root node
		if err := json.Unmarshal(raw, &root); err != nil {
			t.Fatalf("%s: %v in %s", provider, err, raw)
		}
		sheet := root.Properties["sheets"].Items.Properties
		if cell := sheet["rows"].Items.Items; cell.Type != "string" {
			t.Errorf("%s: cell schema %+v", provider, cell)
		}
		if kind := sheet["columns"].Items.Properties["kind"]; len(kind.Enum) != 4 {
			t.Errorf("%s: kind schema %+v", provider, kind)
		}
	}
}

func TestCreateSpreadsheet_DescriptionGuidesTheAssistant(t *testing.T) {
	d := sheetTool("").Description()
	for _, want := range []string{"query result", "never fill in", "500", "30 columns", "32767", "5 MB", "tell the user", "message tool", "MEDIA:"} {
		if !strings.Contains(d, want) {
			t.Errorf("description lacks %q", want)
		}
	}
	// Assistants behind the MCP bridge have no send_file.
	ctx, _ := sheetCtx(t, sheetDMKey, "direct", "u-1")
	for _, text := range []string{d, sheetTool("").Execute(ctx, simpleArgs("f")).ForLLM} {
		if strings.Contains(text, "send_file") {
			t.Errorf("names a tool the assistant may not have: %s", text)
		}
	}
}
