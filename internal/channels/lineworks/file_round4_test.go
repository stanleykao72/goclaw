package lineworks_test

import (
	"context"
	"strings"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
)

// Ways a reply writes a MEDIA: reference to the file at p.
func mediaWritings(p string) []string {
	return []string{
		"MEDIA:" + p,
		"MEDIA:" + p + ".",
		"MEDIA:" + p + "。",
		"**MEDIA:" + p + "**",
		"_MEDIA:" + p + "_",
		"MEDIA:\"" + p + "\"",
		"MEDIA:`" + p + "`",
		"MEDIA:(" + p + ")",
		"(MEDIA:" + p + ")",
		"![圖](MEDIA:" + p + ")",
		`{"image":"MEDIA:` + p + `"}`,
		"MEDIA:" + p + " 請查收",
	}
}

// A file that did arrive is not reported as missing, however the reply names it.
func TestSentFileIsRecognisedInAnyWriting(t *testing.T) {
	for _, name := range []string{"a.pdf", "my report.pdf", "報表（最終）.pdf", "清單 (2).pdf"} {
		r := newRig(t)
		p := r.write(t, name, "x")
		r.send(t, bus.OutboundMessage{Media: r.media(p)})
		for _, w := range mediaWritings(p) {
			before := r.fake.texts()
			m := r.media(p)
			m[0].Caption = w
			r.send(t, bus.OutboundMessage{Media: m})
			got := strings.TrimPrefix(r.fake.texts(), before)
			if strings.Contains(got, sentNothing) || strings.Contains(got, "MEDIA:") || strings.Contains(got, name) {
				t.Errorf("%q: %q", w, got)
			}
		}
	}
}

func TestMediaWebAddressIsNotAFile(t *testing.T) {
	r := newRig(t)
	const in = "SOCIAL MEDIA:www.example.com/x 與 MEDIA:https://example.com/a.png"
	r.send(t, bus.OutboundMessage{Content: in})
	if got := r.fake.texts(); got != in {
		t.Errorf("got %q", got)
	}
}

// No way out of the channel carries a host path.
func TestEveryExitHidesHostPaths(t *testing.T) {
	// Bold marks inside the root itself: only the exit can see the path then.
	bold := func(p string) string { return strings.Replace(p, "/hub/", "/**hub**/", 1) }
	// More text on the same line than any search window.
	tail := strings.Repeat(" .", 200)
	for name, send := range map[string]func(*rig, string){
		"SendText": func(r *rig, p string) {
			if err := r.ch.SendText(context.Background(), "u1", "", "看 "+p); err != nil {
				t.Fatal(err)
			}
		},
		"SendText link": func(r *rig, p string) {
			r.ch.SendText(context.Background(), "u1", "", "[清單]("+p+") 好了")
		},
		"remote caption": func(r *rig, p string) {
			r.send(t, bus.OutboundMessage{Media: []bus.MediaAttachment{{URL: "https://example.com/a/b.png", Caption: "原檔 " + p}}})
		},
		"bold inside": func(r *rig, p string) { r.send(t, bus.OutboundMessage{Content: "在 " + bold(p)}) },
		"bold inside SendText": func(r *rig, p string) {
			r.ch.SendText(context.Background(), "u1", "", "在 "+bold(p))
		},
		"spaces": func(r *rig, _ string) {
			p := r.write(t, "my secret report.pdf", "x")
			r.send(t, bus.OutboundMessage{Content: "在 " + p + " 好了"})
		},
		"quoted, not there": func(r *rig, _ string) {
			r.send(t, bus.OutboundMessage{Content: "在 `" + r.dir + "/no such secret.pdf` 好了"})
		},
		"across chunks": func(r *rig, p string) {
			r.send(t, bus.OutboundMessage{Content: strings.Repeat("字", 1900-20) + " " + bold(p) + " 完"})
		},
		"across chunks SendText": func(r *rig, p string) {
			r.ch.SendText(context.Background(), "u1", "", strings.Repeat("字", 1900-20)+" "+p+" 完")
		},
		"spaces, long line": func(r *rig, _ string) {
			p := r.write(t, "my secret report.pdf", "x")
			r.send(t, bus.OutboundMessage{Content: "在 " + p + tail})
		},
		"MEDIA with spaces, long line": func(r *rig, _ string) {
			p := r.write(t, "my secret report.pdf", "x")
			r.send(t, bus.OutboundMessage{Content: "在 MEDIA:" + p + tail})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			send(r, r.write(t, "secret.txt", "x"))
			got := r.fake.texts()
			if got == "" || strings.Contains(got, "secret") || strings.Contains(got, "report") ||
				strings.Contains(got, "room-channel") {
				t.Errorf("%.200q", got)
			}
			if name == "SendText link" && got != "清單 好了" {
				t.Errorf("%q", got)
			}
			if name == "remote caption" && !strings.Contains(got, "https://example.com/a/b.png") {
				t.Errorf("%q", got)
			}
		})
	}
}
