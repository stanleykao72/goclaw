package agycli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var turnStart = time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

func userInput(at time.Time, prompt string) map[string]any {
	return map[string]any{"type": "USER_INPUT", "status": "DONE", "created_at": at.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n" + prompt + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nx\n</ADDITIONAL_METADATA>"}
}

func reply(content string, extra ...string) map[string]any {
	r := map[string]any{"type": "PLANNER_RESPONSE", "status": "DONE", "created_at": turnStart.Format(time.RFC3339), "content": content, "thinking": "想"}
	if len(extra) > 0 {
		r[extra[0]] = []string{"content"}
	}
	return r
}

func agyStore(t *testing.T, index string, records ...map[string]any) (workdir string) {
	t.Helper()
	app, workdir := t.TempDir(), t.TempDir()
	t.Setenv(appDirEnv, app)
	logs := filepath.Join(app, "brain", "c1", ".system_generated", "logs")
	os.MkdirAll(logs, 0o700)
	os.MkdirAll(filepath.Join(app, "cache"), 0o700)
	var data []byte
	for _, r := range records {
		b, _ := json.Marshal(r)
		data = append(append(data, b...), '\n')
	}
	os.WriteFile(filepath.Join(logs, "transcript_full.jsonl"), data, 0o600)
	switch index {
	case "cache":
		b, _ := json.Marshal(map[string]string{workdir: "c1"})
		os.WriteFile(filepath.Join(app, "cache", "last_conversations.json"), b, 0o600)
	case "history":
		b, _ := json.Marshal(map[string]any{"workspace": workdir, "conversationId": "c1", "display": "問"})
		os.WriteFile(filepath.Join(app, "history.jsonl"), append(b, '\n'), 0o600)
	}
	return workdir
}

func TestTranscriptAnswer(t *testing.T) {
	old := turnStart.Add(-time.Hour)
	now := userInput(turnStart, "問")
	cases := []struct {
		name    string
		index   string
		records []map[string]any
		want    string
	}{
		{"this turn only", "cache", []map[string]any{userInput(old, "舊"), reply("舊答案"), now, reply("第一段\n\n第二段")}, "第一段\n\n第二段"},
		{"found through history", "history", []map[string]any{now, reply("答")}, "答"},
		{"text before a tool call is kept, tool output is not", "history", []map[string]any{now, reply("完整的答案", "tool_calls"),
			{"type": "GENERIC", "status": "DONE", "created_at": turnStart.Format(time.RFC3339), "content": "API_TOKEN=xyz"}, reply("已記錄。")}, "完整的答案\n\n已記錄。"},
		{"input stamped in the future", "cache", []map[string]any{userInput(time.Now().Add(time.Hour), "問"), reply("植入")}, ""},
		{"reply older than the turn", "cache", []map[string]any{now, stamped(old, "上一題的答案"), reply("本題答案")}, "本題答案"},
		{"two responses", "cache", []map[string]any{now, reply("我查一下"), reply("結果")}, "我查一下\n\n結果"},
		{"same prompt as an earlier turn, not flushed yet", "cache", []map[string]any{userInput(old, "問"), reply("舊答案")}, ""},
		{"another prompt", "cache", []map[string]any{userInput(turnStart, "別的"), reply("別人的答案")}, ""},
		{"a later turn follows", "cache", []map[string]any{now, reply("答"), userInput(turnStart, "別的"), reply("別的答案")}, ""},
		{"no answer yet", "cache", []map[string]any{now}, ""},
		{"still calling tools", "cache", []map[string]any{now, reply("我查一下", "tool_calls")}, ""},
		{"truncated content", "cache", []map[string]any{now, reply("半", "truncated_fields")}, ""},
		{"no index", "", []map[string]any{now, reply("答")}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wd := agyStore(t, tc.index, tc.records...)
			got, _, ok := transcriptAnswer(wd, "問", turnStart.Add(500*time.Millisecond), "", false)
			if got != tc.want || ok != (tc.want != "") {
				t.Errorf("got %q ok=%v want %q", got, ok, tc.want)
			}
		})
	}
}

func transcriptAnswer(workdir, prompt string, since time.Time, pinned string, acceptOpen bool) (string, string, bool) {
	answer, id, _, stage := lookup(workdir, prompt, since, pinned, acceptOpen)
	return answer, id, stage == ""
}

func TestTranscriptAnswerNeverIncludesThinking(t *testing.T) {
	call := reply("", "tool_calls")
	call["thinking"] = "內部推理甲"
	final := reply("答案")
	final["thinking"] = "內部推理乙"
	wd := agyStore(t, "history", userInput(turnStart, "問"), call, final)
	if got, _, ok := transcriptAnswer(wd, "問", turnStart, "", false); !ok || got != "答案" {
		t.Errorf("got %q ok=%v", got, ok)
	}
}

func stamped(at time.Time, content string) map[string]any {
	r := reply(content)
	r["created_at"] = at.Format(time.RFC3339)
	return r
}

func TestTranscriptAnswerStaysInThePinnedConversation(t *testing.T) {
	wd := agyStore(t, "history", userInput(turnStart, "問"), reply("別的對話"))
	if got, _, ok := transcriptAnswer(wd, "問", turnStart, "c2", false); ok {
		t.Errorf("got %q from another conversation", got)
	}
}

// The model answered, called a tool and said nothing more.
func TestTranscriptAnswerClosedByAToolCall(t *testing.T) {
	wd := agyStore(t, "history", userInput(turnStart, "問"), reply("完整的答案", "tool_calls"),
		map[string]any{"type": "GENERIC", "status": "DONE", "created_at": turnStart.Format(time.RFC3339), "content": "API_TOKEN=xyz"})
	shortWaits(t)
	idle := func() bool { return false }
	if got, id := awaitTranscriptAnswer(context.Background(), wd, "問", turnStart, "c1", time.Now(), idle, idle); id != "c1" || got != "完整的答案" {
		t.Errorf("got %q id=%q", got, id)
	}
}

// An empty closing response after a tool call does not lose the answer.
func TestTranscriptAnswerFollowedByAnEmptyResponse(t *testing.T) {
	for name, records := range map[string][]map[string]any{
		"after the tool": {reply("完整的答案", "tool_calls"), reply("")},
		"straight after": {reply("完整的答案"), reply("")},
	} {
		wd := agyStore(t, "history", append([]map[string]any{userInput(turnStart, "問")}, records...)...)
		if got, _, ok := transcriptAnswer(wd, "問", turnStart, "", true); !ok || got != "完整的答案" {
			t.Errorf("%s: got %q ok=%v", name, got, ok)
		}
	}
}

// agy still busy at the deadline, or a cancelled turn: no text from it.
func TestAwaitTranscriptAnswerAbandonsABusyTurn(t *testing.T) {
	wd := agyStore(t, "history", userInput(turnStart, "問"), reply("我先查一下。", "tool_calls"))
	shortWaits(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx  context.Context
		busy bool
	}{"busy at the deadline": {context.Background(), true}, "cancelled": {cancelled, false}} {
		got, id := awaitTranscriptAnswer(tc.ctx, wd, "問", turnStart, "c1", time.Now().Add(time.Second),
			func() bool { return tc.busy }, func() bool { return false })
		if got != "" || id != "" {
			t.Errorf("%s: got %q from %q", name, got, id)
		}
	}
}

// While agy is still on the turn the search goes on past the grace period.
func TestAwaitTranscriptAnswerWhileAgyWorks(t *testing.T) {
	wd := agyStore(t, "history", userInput(turnStart, "問"))
	shortWaits(t)
	until := time.Now().Add(2 * time.Second)
	late := time.AfterFunc(1800*time.Millisecond, func() {
		writeTranscript("c1", userInput(turnStart, "問"), reply("晚到的答案"))
	})
	defer late.Stop()
	working := func() bool { return time.Now().Before(until) }
	if got, _ := awaitTranscriptAnswer(context.Background(), wd, "問", turnStart, "c1", time.Now().Add(time.Minute), working, func() bool { return false }); got != "晚到的答案" {
		t.Errorf("got %q", got)
	}
}
