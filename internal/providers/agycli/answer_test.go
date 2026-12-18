package agycli

import (
	"strings"
	"testing"
)

const thought = "▸ Thought for 3s, 200 tokens"

func screen(prompt string, body ...string) string {
	lines := append([]string{"> 上一輪的問題", "  上一輪的答案", "> " + prompt}, body...)
	return strings.Join(append(lines, "────────", "? for shortcuts"), "\n")
}

func TestExtractTurnAnswerThoughtVariants(t *testing.T) {
	cases := []struct {
		name string
		body []string
		want string
	}{
		{"title then answer", []string{thought, "  Checking The Request", "", "  第一段。"}, "第一段。"},
		{"no title, two paragraphs", []string{thought, "  藍色盒子放在二樓。", "", "  鑰匙收在抽屜裡。"}, "藍色盒子放在二樓。\n\n鑰匙收在抽屜裡。"},
		{"no title, blank after summary", []string{thought, "", "  第一段", "", "  第二段"}, "第一段\n\n第二段"},
		{"no title, sentence then list", []string{thought, "  有以下項目：", "  • 甲", "  • 乙"}, "有以下項目：\n• 甲\n• 乙"},
		{"no title, single paragraph", []string{thought, "  只有這一段"}, "只有這一段"},
		{"no title, single english line", []string{thought, "  Done"}, "Done"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := extractTurnAnswer(screen("這次的問題", tc.body...), "這次的問題")
			if got != tc.want {
				t.Errorf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestExtractTurnAnswerNeverReturnsOtherScreenContent(t *testing.T) {
	cases := map[string]string{
		"nothing after echo": screen("這次的問題"),
		"only a thought":     screen("這次的問題", thought),
		"echo not found":     "agy --model x\n> 上一輪的問題\n  上一輪的答案\n? for shortcuts",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if got, _ := extractTurnAnswer(raw, "這次的問題"); got != "" {
				t.Errorf("got %q", got)
			}
		})
	}
}

func TestExtractTurnAnswerMultiLinePrompt(t *testing.T) {
	raw := strings.Join([]string{"> 上一輪", "  舊答案", "> 第一行問題", "  第二行問題", "", "  第四行問題", "", "  本輪答案", "? for shortcuts"}, "\n")
	got, _ := extractTurnAnswer(raw, "第一行問題\n第二行問題\n\n第四行問題")
	if got != "本輪答案" {
		t.Errorf("got %q", got)
	}
}

func TestExtractTurnAnswerQuotingThePromptKeepsItsStart(t *testing.T) {
	got, _ := extractTurnAnswer(screen("特休規定", "  開頭一句", "  你問的特休規定如下"), "特休規定")
	if got != "開頭一句\n你問的特休規定如下" {
		t.Errorf("got %q", got)
	}
}

func TestExtractTurnAnswerKeepsShortASCIIFirstLines(t *testing.T) {
	for _, first := range []string{"OK", "A-1024", "42", "https://example.com/a", "see item 7"} {
		got, _ := extractTurnAnswer(screen("這次的問題", thought, "  "+first, "  後面的說明"), "這次的問題")
		if got != first+"\n後面的說明" {
			t.Errorf("first line %q: got %q", first, got)
		}
	}
}

func TestExtractTurnAnswerOtherEchoGlyph(t *testing.T) {
	// An unknown layout gives no answer rather than other screen content.
	raw := "❯ 這次的問題\n  本輪答案\n? for shortcuts"
	if got, _ := extractTurnAnswer(raw, "這次的問題"); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestExtractTurnAnswerDoesNotAnchorOnAnEarlierAnswer(t *testing.T) {
	raw := "> 上一輪的問題\n  你可以問：這次的問題\n  舊答案\n? for shortcuts"
	if got, _ := extractTurnAnswer(raw, "這次的問題"); got != "" {
		t.Errorf("got %q", got)
	}
}

// Layout captured from agy 1.5.32 (content made up): the thought summary is
// followed by a blank line and no title, and agy hard-wraps at a 2-space gutter.
func TestExtractTurnAnswerLiveLayout(t *testing.T) {
	raw := strings.Join([]string{
		"> 說明茶怎麼泡。", "", "▸ Thought for 4s, 228 tokens    ", "",
		"  第一段先講水溫。", "", "  第二段講保存，這一行很長所以被換行，", "  接在下一行。", "",
		"──────────", ">     ", "──────────", "? for shortcuts    ", "", "",
	}, "\n")
	got, conf := extractTurnAnswer(raw, "說明茶怎麼泡。")
	if want := "第一段先講水溫。\n\n第二段講保存，這一行很長所以被換行，\n接在下一行。"; got != want || conf != ConfidenceHigh {
		t.Errorf("got %q conf=%v", got, conf)
	}
}

// Tool turn captured from agy 1.5.32 (content made up): an expandable thought
// line that carries a summary of the model's reasoning.
func TestExtractTurnAnswerHidesExpandedThought(t *testing.T) {
	raw := screen("盒子裡有什麼",
		"○ Thought for 27.6s (Request demands a list of the box. Constraints must take...)",
		"● Ran (ls -la) (ctrl+o to expand)", "", thought, "", "  有兩支筆。")
	if got, _ := extractTurnAnswer(raw, "盒子裡有什麼"); got != "有兩支筆。" {
		t.Errorf("got %q", got)
	}
}
