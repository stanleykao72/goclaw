package agycli

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSendPromptTellsJustBeforeTyping(t *testing.T) {
	old := inputWait
	inputWait = time.Second
	t.Cleanup(func() { inputWait = old })
	t.Setenv(appDirEnv, t.TempDir())
	// After the first turn agy no longer takes input.
	sess := fakeAgy(t, screenReply("q1", "done")+"\nsleep 2; draw; echo 'Something? for shortcuts'; printf '%s\\n' a b c d")
	record(sess, "q1", "done")
	calls := 0
	ctx := WithBeforeSend(context.Background(), func() { calls++ })
	if _, err := sess.SendPrompt(ctx, "q1"); err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	time.Sleep(3 * time.Second)
	if _, err := sess.SendPrompt(ctx, "q2"); !errors.Is(err, ErrNotSent) || calls != 1 {
		t.Errorf("calls=%d err=%v, want no call and ErrNotSent", calls, err)
	}
}

// An answer taken while its last step still asks for a tool: the tool may yet
// be called.
func TestSendPromptReportsATurnStillOpen(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, screenReply("q1", "looking"))
	turnTimeout(sess, 40*time.Second)
	now := time.Now().Add(2 * time.Second)
	step := stamped(now, "looking")
	step["tool_calls"] = []any{map[string]any{"name": "x"}}
	writeTranscript("c1", userInput(now, "q1"), step)
	writeHistory(map[string]string{"workspace": sess.opts.Workdir, "conversationId": "c1"})
	if r := turn(t, sess, "q1"); r.Answer != "looking" || !r.Unfinished {
		t.Errorf("answer=%q unfinished=%v", r.Answer, r.Unfinished)
	}
}

func TestSendPromptReportsAFinishedTurn(t *testing.T) {
	t.Setenv(appDirEnv, t.TempDir())
	sess := fakeAgy(t, screenReply("q1", "done"))
	record(sess, "q1", "done")
	if r := turn(t, sess, "q1"); r.Unfinished {
		t.Error("a finished turn reported unfinished")
	}
}
