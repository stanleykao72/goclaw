package agycli

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// transcript.go reads a turn's answer from agy's own conversation transcript,
// which holds the model's text as data. The screen only renders it, mixed with
// thought summaries, tool panels and earlier turns.

type transcriptRecord struct {
	Type      string          `json:"type"`
	Status    string          `json:"status"`
	CreatedAt time.Time       `json:"created_at"`
	Content   string          `json:"content"`
	ToolCalls json.RawMessage `json:"tool_calls"`
	Truncated json.RawMessage `json:"truncated_fields"`
}

// How long to keep looking after agy has stopped working: it may still be
// writing. Before a session knows its conversation, agy may also be late
// recording which one belongs to the directory, and nothing else can supply the
// answer.
var (
	transcriptWait   = 10 * time.Second
	conversationWait = 30 * time.Second
	transcriptRetry  = 400 * time.Millisecond
)

// How far ahead of this clock a record may be stamped.
const clockSlack = 5 * time.Second

// Where a lookup stopped; logged so a recurring failure can be told apart.
const (
	noConversation = "no conversation recorded for the work directory"
	noTranscript   = "no transcript file"
	noPrompt       = "this prompt is not in the transcript"
	noReply        = "the turn has no finished reply"
)

// awaitTranscriptAnswer polls until this turn's answer is readable, and returns
// an empty id when it is not. While working reports that agy is still on the
// turn the search goes on, up to deadline; the grace period counts from when it
// stops. On the last try text from a turn that closed on a tool call is
// accepted. No text is taken from a turn that is not over: agy still busy at the
// deadline, or the caller gave up. refused reports that a tool call of the turn
// was refused: text that came with it only announced the call, so it is not
// accepted, and once the conversation is found the wait is short.
func awaitTranscriptAnswer(ctx context.Context, workdir, prompt string, since time.Time, pinned string,
	deadline time.Time, working, refused func() bool) (string, string) {
	grace := transcriptWait
	if pinned == "" {
		grace = conversationWait
	}
	started := time.Now()
	idleSince := started
	for attempt := 1; ; attempt++ {
		busy := working()
		if ctx.Err() != nil || busy && !time.Now().Before(deadline) {
			slog.Warn("agycli: turn not over, no answer taken", "attempts", attempt,
				"waited", time.Since(started).Round(time.Millisecond), "cancelled", ctx.Err() != nil)
			return "", ""
		}
		if busy {
			idleSince = time.Now()
		}
		last := time.Since(idleSince)+transcriptRetry > grace
		answer, id, from, stage := lookup(workdir, prompt, since, pinned, last && !refused())
		if stage == noReply && refused() && time.Since(idleSince) > refusalWait {
			last = true
		}
		waited := time.Since(started).Round(time.Millisecond)
		if stage == "" {
			slog.Info("agycli: answer read from the transcript", "conversation_from", from, "attempts", attempt, "waited", waited)
			return answer, id
		}
		if last {
			slog.Warn("agycli: no answer in the transcript", "stage", stage, "attempts", attempt,
				"waited", waited, "conversation_known", pinned != "")
			return "", ""
		}
		select {
		case <-ctx.Done():
		case <-time.After(transcriptRetry):
		}
	}
}

// finishedAnswer looks for this turn's answer once agy has ended. Only a turn
// that was over counts; the wait is for the files to be complete.
func finishedAnswer(workdir, prompt string, since time.Time, pinned string) (answer, id string) {
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(transcriptRetry) {
		answer, id, _, stage := lookup(workdir, prompt, since, pinned, false)
		if stage == "" {
			return answer, id
		}
		if time.Now().After(deadline) {
			return "", ""
		}
	}
}

// conversation is a transcript id and where it was learned.
type conversation struct{ id, from string }

// lookup returns what the model said in the turn that sent prompt from workdir
// at or after since, the conversation it was found in and where that was
// learned, and where the search stopped ("" means found). pinned, when set, is
// the only conversation considered. It never returns text from another prompt
// or an earlier turn. acceptOpen also takes a turn whose last response asked
// for a tool.
func lookup(workdir, prompt string, since time.Time, pinned string, acceptOpen bool) (answer, id, from, stage string) {
	var found []conversation
	switch {
	case pinned != "":
		found = []conversation{{pinned, "session"}}
	case workdir != "":
		found = conversationIDs(workdir)
	}
	stage = noConversation
	for _, c := range found {
		var text string
		if text, stage = answerFrom(c.id, prompt, since, acceptOpen); stage == "" {
			return text, c.id, c.from, ""
		}
	}
	return "", "", "", stage
}

// conversationIDs returns the conversations agy has recorded for workdir: the
// newest one in its input history, then the one in its last-conversation cache,
// which agy updates minutes late. The first input of a new conversation is
// recorded in the history without an id, then again with it: callers reread.
func conversationIDs(workdir string) []conversation {
	same := map[string]bool{workdir: true}
	if resolved, err := filepath.EvalSymlinks(workdir); err == nil {
		same[resolved] = true
	}
	var ids []conversation

	if data, err := os.ReadFile(HistoryPath()); err == nil {
		newest := ""
		for _, line := range bytes.Split(data, []byte("\n")) {
			var entry struct {
				Workspace      string `json:"workspace"`
				ConversationID string `json:"conversationId"`
			}
			if json.Unmarshal(line, &entry) == nil && same[entry.Workspace] && entry.ConversationID != "" {
				newest = entry.ConversationID
			}
		}
		if newest != "" {
			ids = append(ids, conversation{newest, "history"})
		}
	}
	var last map[string]string
	if data, err := os.ReadFile(filepath.Join(AgyAppDir(), "cache", "last_conversations.json")); err == nil {
		if json.Unmarshal(data, &last) == nil {
			for dir := range same {
				if id := last[dir]; id != "" {
					ids = append(ids, conversation{id, "cache"})
				}
			}
		}
	}

	return ids
}

func answerFrom(id, prompt string, since time.Time, acceptOpen bool) (string, string) {
	if id != filepath.Base(id) {
		return "", noTranscript
	}
	data, err := os.ReadFile(filepath.Join(AgyAppDir(), "brain", id, ".system_generated", "logs", "transcript_full.jsonl"))
	if err != nil {
		return "", noTranscript
	}
	// created_at has whole-second precision.
	since = since.Truncate(time.Second)
	until := time.Now().Add(clockSlack)
	ofThisTurn := func(at time.Time) bool { return !at.Before(since) && !at.After(until) }
	want := squashSpace(prompt)

	var parts []string
	inTurn, complete, open := false, false, false
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r transcriptRecord
		if json.Unmarshal(line, &r) != nil {
			complete, open = false, false // possibly a half-written record of this turn
			continue
		}
		switch r.Type {
		case "USER_INPUT":
			inTurn = ofThisTurn(r.CreatedAt) && squashSpace(userRequest(r.Content)) == want
			parts, complete, open = nil, false, false
		case "PLANNER_RESPONSE":
			if !inTurn || !ofThisTurn(r.CreatedAt) {
				continue
			}
			if bytes.Contains(r.Truncated, []byte("content")) {
				return "", noReply
			}
			// Everything the model said is sent, including text that came
			// with a tool call. Thinking and tool output are other fields
			// and records.
			text := strings.TrimSpace(r.Content)
			if text != "" {
				parts = append(parts, text)
			}
			// The turn ends with a finished response that asks for no tool.
			asksTool := len(r.ToolCalls) > len("null")
			// An empty closing response says nothing about the text before it.
			if text == "" && !asksTool && (r.Status == "DONE" || r.Status == "ERROR") {
				continue
			}
			complete = text != "" && r.Status == "DONE" && !asksTool
			open = r.Status == "DONE" && asksTool
		}
	}
	switch {
	case complete || acceptOpen && open && len(parts) > 0:
		// agy 1.6.0 may close with a zero-width space.
		return strings.TrimRightFunc(strings.Join(parts, "\n\n"), func(r rune) bool {
			return r == '\u200b' || unicode.IsSpace(r)
		}), ""
	case !inTurn:
		return "", noPrompt
	}
	return "", noReply
}

// userRequest unwraps the typed text from a USER_INPUT record.
func userRequest(content string) string {
	_, after, ok := strings.Cut(content, "<USER_REQUEST>")
	if !ok {
		return content
	}
	if end := strings.LastIndex(after, "</USER_REQUEST>"); end >= 0 {
		return after[:end]
	}
	return after
}

func squashSpace(s string) string { return strings.Join(strings.Fields(s), " ") }
