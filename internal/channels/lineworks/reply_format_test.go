package lineworks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
)

type recordClient struct {
	sent   []string
	failAt int // 1-based; 0 never fails
	calls  int
}

func (r *recordClient) SendTextToUser(_ context.Context, _, text string) error {
	r.calls++
	if r.calls == r.failAt {
		return errors.New("boom")
	}
	r.sent = append(r.sent, text)
	return nil
}

func (r *recordClient) SendTextToChannel(ctx context.Context, id, text string) error {
	return r.SendTextToUser(ctx, id, text)
}

func (r *recordClient) InvalidateToken() {}

func deliver(t *testing.T, content string) []string {
	t.Helper()
	rec := &recordClient{}
	c := &Channel{client: rec}
	if err := c.Send(context.Background(), bus.OutboundMessage{ChatID: "u1", Content: content}); err != nil {
		t.Fatal(err)
	}
	return rec.sent
}

func TestSendConvertsMarkdown(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{
			"two column table",
			"| 月份 | 工時（小時） |\n|---|---:|\n| 1 月 | 1,234 |\n| **合計** | 2,345 |",
			"月份：工時（小時）\n・1 月：1,234\n・合計：2,345",
		},
		{
			"multi column table",
			"| 月份 | 工時（小時） | 筆數 |\n| --- | --- | --- |\n| 1 月 | 1,234 | 567 |\n| 合計 | 2,345 | |",
			"【月份】\n・1 月：工時（小時）1,234、筆數 567\n・合計：工時（小時）2,345",
		},
		{
			"table without outer pipes and escaped pipe",
			"假別 | 狀態\n---|---\n特休 | 已核准 \\| 已銷假",
			"假別：狀態\n・特休：已核准 | 已銷假",
		},
		{"header only table", "| 假別 | 狀態 |\n|---|---|", "假別：狀態"},
		{
			"leave status table",
			"| 假別 | 起訖 | 狀態 |\n|:---|:---:|---:|\n| 特休 | 3/1～3/2 | 已核准 |\n| 病假 | 4/8 | 待簽核 |",
			"【假別】\n・特休：起訖 3/1～3/2、狀態 已核准\n・病假：起訖 4/8、狀態 待簽核",
		},
		{"blank first column name", "| | 甲 | 乙 |\n|---|---|---|\n| x | 1 | 2 |", "・x：甲 1、乙 2"},
		{"text on the fence line", "```重要內容 SELECT 1\n```", "重要內容 SELECT 1"},
		{"text on an unclosed fence line", "```這段很重要\n沒有關閉", "這段很重要\n沒有關閉"},
		{"fence info beyond a language", "```python title=\"a.py\"\nx\n```", "python title=\"a.py\"\nx"},
		{"empty after conversion keeps original", "```\n```", "```\n```"},
		{
			"unpaired stars kept",
			"2**10 = 1024、a**b、src/**/*.go、2**3 與 3**4、f(**a, **b)、`x **y** z`、https://a.com/**/b",
			"2**10 = 1024、a**b、src/**/*.go、2**3 與 3**4、f(**a, **b)、x **y** z、https://a.com/**/b",
		},
		{"paired bold removed", "這是**重點**喔、**`碼`**、**https://a.com**", "這是重點喔、碼、https://a.com"},
		{"bold before digits", "**合計**3 筆、**未核**5 筆", "合計3 筆、未核5 筆"},
		{"bold link before punctuation", "請見 **[簽核單](https://a.com/1)**，謝謝", "請見 簽核單（https://a.com/1），謝謝"},
		{"bold url before punctuation", "**https://a.com**，謝謝", "https://a.com，謝謝"},
		{"bold after link", "[簽核單](https://a.com/1)的**狀態**是**已核准**。", "簽核單（https://a.com/1）的狀態是已核准。"},
		{"bold beside letters and slash", "Odoo**模組**與**流程**、**核准**/**駁回**、這是**重點**ABC", "Odoo模組與流程、核准/駁回、這是重點ABC"},
		{"bold italic", "***粗斜***", "*粗斜*"},
		{"bold number before a unit", "工時**120**h", "工時120h"},
		{"bold number before latin", "共**3**pcs", "共3pcs"},
		{"powers kept", "2**10 與 3**4", "2**10 與 3**4"},
		{"bold letter before letter", "**a**b", "ab"},
		{"stars between digits do not close", "**合計 5**3 筆", "**合計 5**3 筆"},
		{"stars between digits after an open bold", "**注意 2**10", "**注意 2**10"},
		{"wildcards kept", "src/** 與 **/*.go", "src/** 與 **/*.go"},
		{"number on the fence line is content", "```500\nx\n```", "500\nx"},
		{"nul kept", "| a\x00b | c |\n|---|---|\n| 1 | 2 |", "a\x00b：c\n・1：2"},
		{"table ends at a fence", "| a | b |\n|---|---|\n| 1 | 2 |\n```sh a|b\nx\n```\n## 後", "a：b\n・1：2\nsh a|b\nx\n後"},
		{"one column table", "| 事項 |\n|---|\n| 請款 |", "事項\n・請款"},
		{
			"ragged table kept",
			"| a | b |\n|---|---|\n| 1 | 2 | 3 |",
			"| a | b |\n|---|---|\n| 1 | 2 | 3 |",
		},
		{"no delimiter kept", "| a | b |\n| 1 | 2 |", "| a | b |\n| 1 | 2 |"},
		{"heading", "## 本月摘要\n#1 不是標題", "本月摘要\n#1 不是標題"},
		{"list", "- 甲\n  * 乙\n+ 丙\n---\n-5 度", "・甲\n  ・乙\n・丙\n---\n-5 度"},
		{
			"link",
			"見[工單](https://example.com/a_(b)?x=1)。arr[i](x)",
			"見工單（https://example.com/a_(b)?x=1）。arr[i](x)",
		},
		{
			"fence",
			"前\n```py\n# 註解\n- x = `a` ** 2\n| a |\n```\n後",
			"前\n# 註解\n- x = `a` ** 2\n| a |\n後",
		},
		{"unclosed fence keeps content", "```\n- x", "- x"},
		{"existing bold and code", "**粗** 與 `code`", "粗 與 code"},
		{"a mention in the reply is only text", `<m userId="a_b-c"> 好`, `＜m userId="a_b-c"> 好`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(deliver(t, tc.in), "§")
			if got != tc.want {
				t.Errorf("got %q\nwant %q", got, tc.want)
			}
		})
	}
}

func lines(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "第 %04d 行：工時資料測試內容\n", i)
	}
	return b.String()
}

func checkChunks(t *testing.T, got []string) {
	t.Helper()
	for i, m := range got {
		if n := len(utf16.Encode([]rune(m))); n > 1900 {
			t.Errorf("chunk %d is %d UTF-16 units", i+1, n)
		}
		if !utf8.ValidString(m) {
			t.Errorf("chunk %d is not valid UTF-8", i+1)
		}
	}
}

func TestSendSingleChunkUnlabelled(t *testing.T) {
	got := deliver(t, "短回覆")
	if len(got) != 1 || got[0] != "短回覆" {
		t.Fatalf("got %q", got)
	}
}

func TestSendTrailingNewlinesDoNotNumber(t *testing.T) {
	got := deliver(t, "短回覆"+strings.Repeat("\n", maxTextLength))
	if len(got) != 1 || got[0] != "短回覆" {
		t.Fatalf("got %q", got)
	}
}

func TestSendNumbersChunksOnLineBoundaries(t *testing.T) {
	in := lines(250)
	got := deliver(t, in)
	if len(got) != 3 {
		t.Fatalf("got %d chunks", len(got))
	}
	checkChunks(t, got)
	var body []string
	for i, m := range got {
		label := fmt.Sprintf("（%d/3）\n", i+1)
		rest, ok := strings.CutPrefix(m, label)
		if !ok {
			t.Fatalf("chunk %d lacks %q", i+1, label)
		}
		body = append(body, rest)
	}
	if strings.Join(body, "\n") != strings.TrimRight(in, "\n") {
		t.Error("content changed or a line was split")
	}
}

func TestSendTruncatesAndSaysSo(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)

	got := deliver(t, lines(600))
	if len(got) != 5 {
		t.Fatalf("got %d chunks", len(got))
	}
	checkChunks(t, got)
	if !strings.HasPrefix(got[0], "（1/5，內容過長，只顯示前 5 則）\n") {
		t.Errorf("first chunk head: %.80q", got[0])
	}
	if !strings.HasPrefix(got[4], "（5/5）\n") || !strings.HasSuffix(got[4], "\n（內容過長，後面未顯示，請縮小範圍再問）") {
		t.Errorf("last chunk wrong")
	}
	if !strings.Contains(logs.String(), "reply truncated") || strings.Contains(logs.String(), "工時資料") {
		t.Errorf("log: %s", logs.String())
	}
}

func TestSendSplitsTableBetweenRows(t *testing.T) {
	var b strings.Builder
	b.WriteString("| 單號 | 狀態 | 說明 |\n|---|---|---|\n")
	for i := range 80 {
		fmt.Fprintf(&b, "| A%03d | 待簽核 | 等主管確認後送出 |\n", i)
	}
	got := deliver(t, b.String())
	if len(got) < 2 {
		t.Fatalf("got %d chunks", len(got))
	}
	checkChunks(t, got)
	for _, m := range got {
		for _, row := range strings.Split(m, "\n")[1:] {
			if row == "【單號】" {
				continue
			}
			if !strings.HasPrefix(row, "・A") || !strings.HasSuffix(row, "說明 等主管確認後送出") {
				t.Errorf("row split: %q", row)
			}
		}
	}
}

func TestSendHardCutKeepsRunesURLsAndMentions(t *testing.T) {
	for _, atom := range []string{"https://example.com/very/long/path?id=1234567890", `<m userId="abcdef-123456">`} {
		for pad := 1840; pad < 1900; pad++ {
			got := cut(t, atom, strings.Repeat("字", pad)+atom+strings.Repeat("尾", 100))
			checkChunks(t, got)
			whole := 0
			for _, m := range got {
				whole += strings.Count(m, atom)
			}
			if whole != 1 {
				t.Fatalf("pad %d: %q was split", pad, atom)
			}
		}
	}
}

func TestSendGroupMentionCountsAgainstLimit(t *testing.T) {
	rec := &recordClient{}
	c := &Channel{client: rec}
	c.groupChats.Store("g1", struct{}{})
	if err := c.Send(context.Background(), bus.OutboundMessage{ChatID: "g1", Content: strings.Repeat("字", 3000),
		Metadata: map[string]string{metaAsker: "user-1"}}); err != nil {
		t.Fatal(err)
	}
	checkChunks(t, rec.sent)
	if !strings.Contains(rec.sent[0], `<m userId="user-1"> 字`) {
		t.Errorf("mention lost: %.80q", rec.sent[0])
	}
}

func TestSendChunkFailureStopsAndLogs(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)

	rec := &recordClient{failAt: 2}
	c := &Channel{client: rec}
	err := c.Send(context.Background(), bus.OutboundMessage{ChatID: "u1", Content: lines(250)})
	if err == nil || rec.calls != 2 || len(rec.sent) != 1 {
		t.Fatalf("err=%v calls=%d sent=%d", err, rec.calls, len(rec.sent))
	}
	out := logs.String()
	if !strings.Contains(out, "chunk=2") || !strings.Contains(out, "total=3") || strings.Contains(out, "工時資料") {
		t.Errorf("log: %s", out)
	}
}

// The platform counts characters; emoji are counted as two, the safer reading.
func TestSendLimitBoundaries(t *testing.T) {
	cases := map[string]struct {
		unit  string // two UTF-16 units each
		exact int    // repeats that fill exactly one message
	}{
		"cjk":   {"中文", 950},
		"mixed": {"a字", 950},
		"emoji": {"😀", 950},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			full := strings.Repeat(tc.unit, tc.exact)
			if got := deliver(t, full); len(got) != 1 || got[0] != full {
				t.Fatalf("at the limit: got %d chunks", len(got))
			}
			over := full + tc.unit
			got := deliver(t, over)
			if len(got) != 2 {
				t.Fatalf("over the limit: got %d chunks", len(got))
			}
			checkChunks(t, got)
			body := strings.TrimPrefix(got[0], "（1/2）\n") + strings.TrimPrefix(got[1], "（2/2）\n")
			if body != over {
				t.Error("content changed")
			}
		})
	}
}

func TestSendTextUsesTheSameLimit(t *testing.T) {
	rec := &recordClient{}
	c := &Channel{client: rec}
	if err := c.SendText(context.Background(), "u1", "", strings.Repeat("字", 1900)); err != nil {
		t.Fatal(err)
	}
	if len(rec.sent) != 1 {
		t.Fatalf("got %d chunks", len(rec.sent))
	}
}

func TestSendHardCutKeepsAwkwardSpans(t *testing.T) {
	const mention = `<m userId="abcdef-123456">`
	cases := map[string]struct {
		text  string
		whole []string
	}{
		"url with CJK path":       {"https://ja.wikipedia.org/wiki/日本語の記事/abc", []string{"https://ja.wikipedia.org/wiki/日本語の記事/abc"}},
		"uppercase scheme":        {"HTTPS://EXAMPLE.COM/VERY/LONG/PATH", []string{"HTTPS://EXAMPLE.COM/VERY/LONG/PATH"}},
		"mailto":                  {"mailto:someone@example.com", []string{"mailto:someone@example.com"}},
		"mention right after url": {"https://example.com" + mention, []string{"https://example.com", mention}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for pad := 1840; pad < 1900; pad++ {
				got := cut(t, tc.text, strings.Repeat("字", pad)+tc.text+" "+strings.Repeat("尾", 100))
				checkChunks(t, got)
				for _, atom := range tc.whole {
					if strings.Count(strings.Join(got, "§"), atom) != 1 {
						t.Fatalf("pad %d: %q was split", pad, atom)
					}
				}
			}
		})
	}
}

func TestSendNeverSendsBlankChunks(t *testing.T) {
	long := strings.Repeat("字", 1900)
	for name, in := range map[string]string{
		"blank line first": "  \n" + long,
		"blank run inside": long + "\n" + strings.Repeat(" ", 4000) + "\n尾",
		"newline after":    long + "\n",
	} {
		rec := &recordClient{}
		c := &Channel{client: rec}
		if err := c.SendText(context.Background(), "u1", "", in); err != nil {
			t.Fatal(err)
		}
		for path, got := range map[string][]string{"Send": deliver(t, in), "SendText": rec.sent} {
			for i, m := range got {
				body := m
				if _, after, ok := strings.Cut(m, "）\n"); ok {
					body = after
				}
				if strings.TrimSpace(body) == "" {
					t.Errorf("%s %s: chunk %d is blank", name, path, i+1)
				}
			}
		}
	}
}

func TestSendTrailingBlanksDoNotTruncate(t *testing.T) {
	for _, blank := range []string{" ", "　"} {
		in := strings.Repeat(strings.Repeat("字", 1890)+"\n", 5) + strings.Repeat(blank, 10)
		for _, m := range deliver(t, in) {
			if strings.Contains(m, "內容過長") {
				t.Fatalf("trailing %q reported as truncated", blank)
			}
		}
	}
}

func TestSplitMessageIsNotQuadratic(t *testing.T) {
	for name, in := range map[string]string{
		"plain": strings.Repeat("a", 2<<20),
		"urls":  strings.Repeat("https://a.io/", 1<<17),
	} {
		start := time.Now()
		parts := splitMessage(in, 1900)
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s took %s", name, d)
		}
		if strings.Join(parts, "") != in {
			t.Errorf("%s: content changed", name)
		}
	}
}

func TestSendTextKeepsMarkdown(t *testing.T) {
	rec := &recordClient{}
	c := &Channel{client: rec}
	if err := c.SendText(context.Background(), "u1", "", "- 指令說明 `x`"); err != nil {
		t.Fatal(err)
	}
	if rec.sent[0] != "- 指令說明 x" {
		t.Errorf("got %q", rec.sent[0])
	}
}

// cut delivers text. A reply's own mention tags never reach the chunker, so a
// case holding one tests the chunker itself: the channel's own tag relies on it.
func cut(t *testing.T, span, text string) []string {
	t.Helper()
	if strings.Contains(span, "<m ") {
		got, _ := numberedChunks(text, chunkLength, maxSendChunks)
		return got
	}
	return deliver(t, text)
}
