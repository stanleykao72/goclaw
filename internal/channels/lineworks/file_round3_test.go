package lineworks_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// Only the channel's own tag may mention anyone, in every chunk.
func TestMentionTagsBecomeText(t *testing.T) {
	const all = `<m userId="all">`
	long := strings.Repeat("字", 1900) + " <M userId='all'> " + strings.Repeat("字", 100)
	for name, send := range map[string]func(*rig){
		"body": func(r *rig) {
			r.sendAs(t, "asker-a", bus.OutboundMessage{Content: all + " 好 `" + all + "` &lt;m userId=\"all\"&gt; < m userId=all>"})
		},
		"later chunk": func(r *rig) { r.sendAs(t, "asker-a", bus.OutboundMessage{Content: long}) },
		"caption": func(r *rig) {
			m := r.media(r.write(t, "a.pdf", "x"))
			m[0].Caption = all
			r.sendAs(t, "asker-a", bus.OutboundMessage{Media: m})
		},
		"file as text": func(r *rig) {
			r.fake.failPost = true
			r.sendAs(t, "asker-a", bus.OutboundMessage{Media: r.media(r.write(t, "a.txt", "看 "+all))})
		},
		"file name": func(r *rig) {
			r.sendAs(t, "asker-a", bus.OutboundMessage{Media: r.media(r.write(t, all+".pdf", "x"))})
		},
		"SendText": func(r *rig) {
			if err := r.ch.SendText(context.Background(), "", "chat-1", all); err != nil {
				t.Fatal(err)
			}
		},
	} {
		r := newRig(t)
		r.ch.RememberAsker("chat-1", "asker-a")
		send(r)
		got := r.fake.texts()
		own := `<m userId="asker-a"> `
		want := 1
		if name == "SendText" {
			want = 0
		}
		rest := strings.ToLower(strings.Replace(got, own, "", 1))
		if got == "" || strings.Count(got, own) != want || strings.Contains(rest, "<m ") || strings.Contains(rest, "< m ") {
			t.Errorf("%s: %.300q", name, got)
		}
	}
	r := newRig(t)
	r.send(t, bus.OutboundMessage{Content: "1 < 2 > 0，<main> 與 <model>"})
	if got := r.fake.texts(); got != "1 < 2 > 0，<main> 與 <model>" {
		t.Errorf("plain brackets changed: %q", got)
	}
}

// Versions of one file share its place among the five; a version that cannot
// go is reported.
func TestVersionsOfAFileShareOnePlace(t *testing.T) {
	r := newRig(t)
	var path string
	for i := range 7 {
		path = r.write(t, "a.pdf", strings.Repeat("v", i+1))
		r.send(t, bus.OutboundMessage{Media: r.media(path)})
	}
	if got := r.fake.files("file"); got != 7 || r.fake.uploads["a.pdf"] != "vvvvvvv" {
		t.Fatalf("files=%d last=%q texts=%q", got, r.fake.uploads["a.pdf"], r.fake.texts())
	}
	r.send(t, bus.OutboundMessage{Media: r.files5xx(t, "other.pdf")})
	if got := r.fake.files("file"); got != 8 {
		t.Fatalf("another file after many versions: files=%d", got)
	}
	b := make([]byte, 18<<20)
	for range 3 { // the total size still bounds the versions
		rand.Read(b[:16])
		os.WriteFile(path, b, 0o600)
		r.send(t, bus.OutboundMessage{Media: r.media(path)})
	}
	if got := r.fake.files("file"); got != 10 || !strings.Contains(r.fake.texts(), "還有 1 個檔案沒有送出") {
		t.Errorf("files=%d texts=%q", got, r.fake.texts())
	}
}

func TestMediaMarkerWithoutASend(t *testing.T) {
	r := newRig(t)
	p := r.write(t, "a.pdf", "x")
	r.send(t, bus.OutboundMessage{Content: "好了 MEDIA:~/w/x.txt"})
	m := r.media(r.write(t, "b.pdf", "y"))
	m[0].Caption = "附件 MEDIA:" + p
	r.send(t, bus.OutboundMessage{Media: m})
	got := r.fake.texts()
	if strings.Contains(got, "MEDIA:") || strings.Contains(got, "~/w") || strings.Count(got, sentNothing) != 2 {
		t.Errorf("texts=%q", got)
	}
}

func TestBlockedExtensionUsesTheShownName(t *testing.T) {
	for _, name := range []string{"b.exe ", "c.exe.", "d.e\u200bxe", "e.exe . ."} {
		r := newRig(t)
		r.send(t, bus.OutboundMessage{Media: r.media(r.write(t, name, "x"))})
		if r.fake.files("file") != 0 || !strings.Contains(r.fake.texts(), sendFailed) {
			t.Errorf("%q: uploads=%v", name, r.fake.uploads)
		}
	}
}

func TestRepeatedFileIsNotAnnounced(t *testing.T) {
	r := newRig(t)
	p := r.write(t, "a.pdf", "x")
	r.ch.RememberAsker("chat-1", "asker-a")
	for range 3 {
		r.sendAs(t, "asker-a", bus.OutboundMessage{Media: r.media(p)})
	}
	if got := r.fake.texts(); strings.Count(got, "檔案：a.pdf") != 1 || strings.Count(got, "<m ") != 1 {
		t.Errorf("texts=%q", got)
	}
}

// A request that runs long does not forget what it sent.
func TestLongRequestRemembersItsFiles(t *testing.T) {
	r := newRig(t)
	p := r.write(t, "a.pdf", "x")
	r.ch.RememberAsker("chat-1", "asker-a")
	r.sendAs(t, "asker-a", bus.OutboundMessage{Media: r.media(p)})
	r.ch.Age("chat-1", "asker-a")
	r.sendAs(t, "asker-a", bus.OutboundMessage{Content: "好了", MentionedFiles: []string{p}})
	if strings.Contains(r.fake.texts(), sentNothing) {
		t.Errorf("texts=%q", r.fake.texts())
	}
	// Asked again and not sent again: the user is told.
	r.ch.RememberAsker("chat-1", "asker-a")
	r.sendAs(t, "asker-a", bus.OutboundMessage{Content: "給你", MentionedFiles: []string{p}})
	if !strings.Contains(r.fake.texts(), sentNothing) {
		t.Errorf("texts=%q", r.fake.texts())
	}
}

// workbook builds a small real .xlsx.
func workbook(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"[Content_Types].xml": `<?xml version="1.0"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>`,
		"xl/workbook.xml":     `<?xml version="1.0"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheets><sheet name="虛構資料" sheetId="1"/></sheets></workbook>`,
	} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// A real workbook sent with the message tool arrives as a file, byte for byte,
// in a direct chat and in a group.
func TestWorkbookArrivesAsFile(t *testing.T) {
	const name = "測試數量表.xlsx"
	for _, c := range []struct{ asker, text string }{
		{"", ""},
		{"asker-a", `<m userId="asker-a"> 檔案：` + name},
	} {
		r := newRig(t)
		if c.asker != "" {
			r.ch.RememberAsker("chat-1", c.asker)
		}
		content := workbook(t)
		path := r.write(t, name, content)
		tool := tools.NewMessageTool(r.root, true)
		tool.SetMessageBus(r.bus)
		ctx := tools.WithToolWorkspace(context.Background(), r.dir)
		ctx = store.WithUserID(ctx, user)
		ctx = tools.WithToolChannel(ctx, "lw")
		ctx = tools.WithToolChatID(ctx, "chat-1")
		if res := tool.Execute(ctx, map[string]any{"action": "send", "message": "MEDIA:" + path}); res.IsError {
			t.Fatal(res.ForLLM)
		}
		msg, ok := r.bus.SubscribeOutbound(ctx)
		if !ok {
			t.Fatal("nothing published")
		}
		r.send(t, msg)
		if r.fake.files("file") != 1 || r.fake.uploads[name] != content || r.fake.texts() != c.text {
			t.Errorf("asker=%q files=%d same=%v texts=%q", c.asker, r.fake.files("file"), r.fake.uploads[name] == content, r.fake.texts())
		}
	}
}
