package agycli

import "testing"

// agy 1.6.0 closes a turn with a zero-width space, sometimes after an empty
// response and an error: the answer is taken at once and ends cleanly.
func TestTranscriptAnswerDropsInvisibleTail(t *testing.T) {
	for name, records := range map[string][]map[string]any{
		"after the tool":     {reply("答案", "run_command"), reply("\u200b")},
		"after an empty one": {reply("答案", "run_command"), reply(""), reply("\u200b")},
	} {
		wd := agyStore(t, "history", append([]map[string]any{userInput(turnStart, "問")}, records...)...)
		if got, _, ok := transcriptAnswer(wd, "問", turnStart, "", false); !ok || got != "答案" {
			t.Errorf("%s: got %q ok=%v", name, got, ok)
		}
	}
}
