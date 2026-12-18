package lineworks_test

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
)

func (r *rig) sendAs(t *testing.T, asker string, msg bus.OutboundMessage) {
	t.Helper()
	msg.Metadata = map[string]string{"group_id": "chat-1", "lw_asker": asker}
	r.send(t, msg)
}

func (r *rig) files5xx(t *testing.T, names ...string) []bus.MediaAttachment {
	t.Helper()
	var out []bus.MediaAttachment
	for _, n := range names {
		out = append(out, r.media(r.write(t, n, n))...)
	}
	return out
}

func TestAtMostFiveFilesPerRequest(t *testing.T) {
	r := newRig(t)
	media := r.files5xx(t, "1.pdf", "2.pdf", "3.pdf", "4.pdf")
	r.send(t, bus.OutboundMessage{Media: media})
	// The same request goes on: one duplicate, three more.
	r.send(t, bus.OutboundMessage{Media: append(media[:1:1], r.files5xx(t, "5.pdf", "6.pdf", "7.pdf", "5.pdf")...)})
	if got := r.fake.files("file"); got != 5 {
		t.Errorf("files sent=%d", got)
	}
	if !strings.Contains(r.fake.texts(), "還有 2 個檔案沒有送出") {
		t.Errorf("texts=%q", r.fake.texts())
	}
}

func TestTotalSizeLimit(t *testing.T) {
	r := newRig(t)
	var media []bus.MediaAttachment
	for i := range 3 {
		p := r.write(t, strconv.Itoa(i)+".pdf", "")
		b := make([]byte, 18<<20)
		rand.Read(b[:16])
		os.WriteFile(p, b, 0o600)
		media = append(media, r.media(p)...)
	}
	r.send(t, bus.OutboundMessage{Media: media})
	if r.fake.files("file") != 2 || !strings.Contains(r.fake.texts(), "還有 1 個檔案沒有送出") {
		t.Errorf("files=%d texts=%q", r.fake.files("file"), r.fake.texts())
	}
}

// Another person speaking changes neither who is mentioned nor what was sent.
func TestInterjectionChangesNothing(t *testing.T) {
	r := newRig(t)
	path := r.write(t, "a.pdf", "x")
	r.ch.RememberAsker("chat-1", "asker-a")
	r.sendAs(t, "asker-a", bus.OutboundMessage{Media: r.media(path)})
	r.ch.RememberAsker("chat-1", "asker-b") // asks something while a's turn runs
	r.sendAs(t, "asker-a", bus.OutboundMessage{Content: "好了", MentionedFiles: []string{path}})
	got := r.fake.texts()
	if strings.Contains(got, "asker-b") || strings.Contains(got, sentNothing) || !strings.Contains(got, `<m userId="asker-a"> 好了`) {
		t.Errorf("texts=%q", got)
	}
}

func TestNoticeOnlyForAMentionedFileThatWasNotSent(t *testing.T) {
	r := newRig(t)
	sent, other := r.write(t, "a.pdf", "x"), r.write(t, "b.pdf", "y")
	r.send(t, bus.OutboundMessage{Content: "設定在（主機路徑）"})
	r.send(t, bus.OutboundMessage{Media: r.media(sent)})
	r.send(t, bus.OutboundMessage{Content: "一", MentionedFiles: []string{sent}})
	if strings.Contains(r.fake.texts(), sentNothing) {
		t.Fatalf("texts=%q", r.fake.texts())
	}
	r.send(t, bus.OutboundMessage{Content: "二", MentionedFiles: []string{sent, other}})
	if strings.Count(r.fake.texts(), sentNothing) != 1 {
		t.Errorf("texts=%q", r.fake.texts())
	}
}

func TestFileNamesKeepTheirDigits(t *testing.T) {
	r := newRig(t)
	r.send(t, bus.OutboundMessage{Media: r.files5xx(t, "報表202612181230.pdf", "INV-2026121800001.pdf")})
	for _, n := range []string{"報表202612181230.pdf", "INV-2026121800001.pdf"} {
		if _, ok := r.fake.uploads[n]; !ok {
			t.Errorf("uploads=%v", r.fake.uploads)
		}
	}
}

func TestSpecialAndLinkedFilesAreRefused(t *testing.T) {
	r := newRig(t)
	fifo := filepath.Join(r.dir, "p.pdf")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); r.send(t, bus.OutboundMessage{Media: r.media(fifo)}) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked on a FIFO")
	}
	if r.fake.files("file") != 0 || r.fake.texts() != sendFailed {
		t.Errorf("messages=%v", r.fake.messages)
	}
}

func TestSlowUploadsEndWithANotice(t *testing.T) {
	r := newRig(t)
	r.ch.SetFilesTimeout(300 * time.Millisecond)
	r.fake.delay = 200 * time.Millisecond
	start := time.Now()
	r.send(t, bus.OutboundMessage{Media: r.files5xx(t, "1.pdf", "2.pdf", "3.pdf", "4.pdf")})
	if time.Since(start) > 3*time.Second || !strings.Contains(r.fake.texts(), "沒有送出") && !strings.Contains(r.fake.texts(), "無法傳送") {
		t.Errorf("took %v texts=%q", time.Since(start), r.fake.texts())
	}
}

// A file-only message mentions the asker even when the first file is refused.
func TestRefusedFirstFileStillMentions(t *testing.T) {
	r := newRig(t)
	media := append(r.media(r.write(t, "a.exe", "x")), r.media(r.write(t, "b.pdf", "y"))...)
	r.ch.RememberAsker("chat-1", "asker-a")
	r.sendAs(t, "asker-a", bus.OutboundMessage{Media: media})
	if !strings.HasPrefix(r.fake.texts(), `<m userId="asker-a">`) || r.fake.files("file") != 1 {
		t.Errorf("messages=%v", r.fake.messages)
	}
}
