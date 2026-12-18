package lineworks_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels/lineworks"
	"github.com/nextlevelbuilder/goclaw/internal/hostpaths"
	lw "github.com/nextlevelbuilder/goclaw/internal/lineworks"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

const (
	sentNothing = "（提醒：提到的檔案這次沒有送出，需要的話請叫我再傳一次。）"
	sendFailed  = "（這個檔案無法傳送。）"
)

// fakeLW stands in for the LINE WORKS auth, API and upload hosts.
type fakeLW struct {
	mu        sync.Mutex
	messages  []map[string]any // content of each message sent
	paths     []string         // endpoint of each message sent
	uploads   map[string]string
	uploadURL string
	failPost  bool
	leaked    bool // a token reached a host that is not LINE WORKS
	delay     time.Duration
}

func (f *fakeLW) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	host := r.Header.Get("X-Orig-Host")
	switch {
	case strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token"):
		w.Write([]byte(`{"access_token":"tok","expires_in":"3600"}`))
	case strings.HasSuffix(r.URL.Path, "/attachments"):
		u := f.uploadURL
		if u == "" {
			u = "https://apis-storage.worksmobile.com/upload/f1"
		}
		json.NewEncoder(w).Encode(map[string]string{"fileId": "f1", "uploadUrl": u})
	case strings.HasPrefix(r.URL.Path, "/upload/"):
		time.Sleep(f.delay)
		if !strings.HasSuffix(host, ".worksmobile.com") {
			f.leaked = true
		}
		if f.failPost {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/upload/redirect" {
			http.Redirect(w, r, "https://evil.example.com/upload/stolen", http.StatusTemporaryRedirect)
			return
		}
		file, header, err := r.FormFile("Filedata")
		if err != nil || r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(file)
		f.uploads[header.Filename] = string(data)
		w.WriteHeader(http.StatusCreated)
	case strings.HasSuffix(r.URL.Path, "/messages"):
		var body struct{ Content map[string]any }
		json.NewDecoder(r.Body).Decode(&body)
		f.messages = append(f.messages, body.Content)
		f.paths = append(f.paths, r.URL.Path)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeLW) texts() string {
	var all []string
	for _, m := range f.messages {
		if s, ok := m["text"].(string); ok {
			all = append(all, s)
		}
	}
	return strings.Join(all, "\n")
}

func (f *fakeLW) files(kind string) int {
	n := 0
	for _, m := range f.messages {
		if m["type"] == kind && m["fileId"] == "f1" {
			n++
		}
	}
	return n
}

type rewrite struct {
	to   *url.URL
	base http.RoundTripper
}

func (t rewrite) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header.Set("X-Orig-Host", r.URL.Host)
	c.URL.Scheme, c.URL.Host, c.Host = t.to.Scheme, t.to.Host, t.to.Host
	return t.base.RoundTrip(c)
}

var realTransport = http.DefaultTransport

type rig struct {
	fake *fakeLW
	ch   *lineworks.Channel
	bus  *bus.MessageBus
	root string // workspace shared by all conversations of one chat channel
	dir  string // this conversation's directory
}

const user = "u-asker"

func newRig(t *testing.T) *rig {
	t.Helper()
	fake := &fakeLW{uploads: map[string]string{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	to, _ := url.Parse(srv.URL)
	old := http.DefaultTransport
	http.DefaultTransport = rewrite{to: to, base: realTransport}
	t.Cleanup(func() { http.DefaultTransport = old })

	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	tokens, err := lw.NewTokenSource(lw.AuthConfig{ClientID: "c", ClientSecret: "s", ServiceAccount: "a",
		PrivateKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))})
	if err != nil {
		t.Fatal(err)
	}
	client, err := lw.NewClient(lw.ClientConfig{BotID: "1", Tokens: tokens})
	if err != nil {
		t.Fatal(err)
	}
	mb := bus.New()
	root := filepath.Join(t.TempDir(), "hub", "room-channel")
	dir := filepath.Join(root, user)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	hostpaths.AddRoot(root) // as the gateway does for its workspace
	return &rig{fake: fake, ch: lineworks.New(lineworks.ClientAdapter(client), lineworks.Config{}, mb), bus: mb, root: root, dir: dir}
}

func (r *rig) write(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(r.dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func (r *rig) send(t *testing.T, msg bus.OutboundMessage) {
	t.Helper()
	if msg.ChatID == "" {
		msg.ChatID = "chat-1"
	}
	if err := r.ch.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if strings.Contains(r.fake.texts(), filepath.Dir(r.root)) {
		t.Errorf("host path sent to user:\n%s", r.fake.texts())
	}
}

func (r *rig) media(path string) []bus.MediaAttachment {
	return []bus.MediaAttachment{{URL: path, Root: r.dir}}
}

// The reported case: a group assistant writes a txt file in its conversation
// directory and sends it with the message tool.
func TestMessageToolFileArrivesAsFile(t *testing.T) {
	r := newRig(t)
	path := r.write(t, "清單.txt", "一\n二\n")

	tool := tools.NewMessageTool(r.root, true)
	tool.SetMessageBus(r.bus)
	ctx := tools.WithToolWorkspace(context.Background(), r.dir)
	ctx = store.WithUserID(ctx, user)
	ctx = tools.WithToolChannel(ctx, "room-channel")
	ctx = tools.WithToolChannelType(ctx, "lineworks")
	ctx = tools.WithToolChatID(ctx, "chat-1")
	ctx = tools.WithToolPeerKind(ctx, "group")
	ctx = tools.WithToolSessionKey(ctx, "agent:a:room-channel:group:chat-1")
	ctx = store.WithSenderID(ctx, "lineworks:asker-id")
	if res := tool.Execute(ctx, map[string]any{"action": "send", "message": "MEDIA:" + path}); res.IsError {
		t.Fatalf("tool: %s", res.ForLLM)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	msg, ok := r.bus.SubscribeOutbound(waitCtx)
	if !ok {
		t.Fatal("nothing published")
	}
	r.ch.RememberAsker("chat-1", "asker-id") // as the inbound group message did
	r.send(t, msg)
	if r.fake.files("file") != 1 || r.fake.uploads["清單.txt"] != "一\n二\n" {
		t.Fatalf("messages=%v uploads=%v", r.fake.messages, r.fake.uploads)
	}
	if !strings.HasPrefix(r.fake.texts(), `<m userId="asker-id">`) {
		t.Errorf("no mention: %q", r.fake.texts())
	}
	for _, p := range r.fake.paths {
		if !strings.HasSuffix(p, "/channels/chat-1/messages") {
			t.Errorf("sent to %s", p)
		}
	}
	// The reply that follows names the file; it was sent, so no notice.
	r.sendAs(t, "asker-id", bus.OutboundMessage{Content: "已傳送 " + path, MentionedFiles: []string{path}})
	if strings.Contains(r.fake.texts(), sentNothing) || !strings.Contains(r.fake.texts(), "已傳送 "+hostpaths.Placeholder+"/清單.txt") {
		t.Errorf("texts=%q", r.fake.texts())
	}
}

func TestMessageToolRefusesAnotherRecipient(t *testing.T) {
	r := newRig(t)
	path := r.write(t, "a.txt", "x")
	tool := tools.NewMessageTool(r.root, true)
	tool.SetMessageBus(r.bus)
	ctx := tools.WithToolWorkspace(context.Background(), r.dir)
	ctx = store.WithUserID(ctx, user)
	ctx = tools.WithToolChannel(ctx, "room-channel")
	ctx = tools.WithToolChannelType(ctx, "lineworks")
	ctx = tools.WithToolChatID(ctx, "chat-1")
	ctx = tools.WithToolSessionKey(ctx, "agent:a:room-channel:direct:chat-1")
	res := tool.Execute(ctx, map[string]any{"action": "send", "target": "chat-2", "message": "MEDIA:" + path,
		"forward": true, "forward_reason": "asked"})
	if !res.IsError {
		t.Errorf("file to another chat accepted: %s", res.ForLLM)
	}
}

func TestImageSentAsImage(t *testing.T) {
	r := newRig(t)
	r.send(t, bus.OutboundMessage{Media: r.media(r.write(t, "p.png", "png"))})
	if r.fake.files("image") != 1 {
		t.Errorf("messages=%v", r.fake.messages)
	}
}

func TestRefusedFiles(t *testing.T) {
	cases := map[string]func(t *testing.T, r *rig) bus.MediaAttachment{
		"no conversation (scheduled or shared workspace)": func(t *testing.T, r *rig) bus.MediaAttachment {
			return bus.MediaAttachment{URL: r.write(t, "a.txt2", "x")}
		},
		"another user's file": func(t *testing.T, r *rig) bus.MediaAttachment {
			other := filepath.Join(r.root, "u-other")
			os.MkdirAll(other, 0o755)
			p := filepath.Join(other, "secret.pdf")
			os.WriteFile(p, []byte("x"), 0o600)
			return bus.MediaAttachment{URL: p, Root: r.dir}
		},
		"traversal": func(t *testing.T, r *rig) bus.MediaAttachment {
			os.WriteFile(filepath.Join(r.root, "up.pdf"), []byte("x"), 0o600)
			return bus.MediaAttachment{URL: r.dir + "/../up.pdf", Root: r.dir}
		},
		"symlink": func(t *testing.T, r *rig) bus.MediaAttachment {
			link := filepath.Join(r.dir, "link.pdf")
			os.Symlink(r.write(t, "real.pdf", "x"), link)
			return bus.MediaAttachment{URL: link, Root: r.dir}
		},
		"linked directory leading outside": func(t *testing.T, r *rig) bus.MediaAttachment {
			out := t.TempDir()
			os.WriteFile(filepath.Join(out, "o.pdf"), []byte("x"), 0o600)
			os.Symlink(out, filepath.Join(r.dir, "d"))
			return bus.MediaAttachment{URL: filepath.Join(r.dir, "d", "o.pdf"), Root: r.dir}
		},
		"hard link": func(t *testing.T, r *rig) bus.MediaAttachment {
			p := filepath.Join(r.dir, "hard.pdf")
			os.Link(r.write(t, "src.pdf", "x"), p)
			return bus.MediaAttachment{URL: p, Root: r.dir}
		},
		"blocked extension": func(t *testing.T, r *rig) bus.MediaAttachment {
			return r.media(r.write(t, "run.EXE", "x"))[0]
		},
		"too large": func(t *testing.T, r *rig) bus.MediaAttachment {
			p := r.write(t, "big.pdf", "")
			os.Truncate(p, 20<<20+1)
			return r.media(p)[0]
		},
		"upload rejected": func(t *testing.T, r *rig) bus.MediaAttachment {
			r.fake.failPost = true
			return r.media(r.write(t, "a.pdf", "x"))[0]
		},
		"upload url on a foreign host": func(t *testing.T, r *rig) bus.MediaAttachment {
			r.fake.uploadURL = "https://evil.example.com/upload/x"
			return r.media(r.write(t, "a.pdf", "x"))[0]
		},
		"upload redirected": func(t *testing.T, r *rig) bus.MediaAttachment {
			r.fake.uploadURL = "https://apis-storage.worksmobile.com/upload/redirect"
			return r.media(r.write(t, "a.pdf", "x"))[0]
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			m := setup(t, r)
			r.send(t, bus.OutboundMessage{Media: []bus.MediaAttachment{m}})
			if r.fake.files("file")+r.fake.files("image") != 0 || r.fake.leaked {
				t.Errorf("sent: %v leaked=%v", r.fake.messages, r.fake.leaked)
			}
			if r.fake.texts() != sendFailed {
				t.Errorf("texts=%q", r.fake.texts())
			}
		})
	}
}

func TestShortTextFileFallsBackToText(t *testing.T) {
	r := newRig(t)
	r.fake.failPost = true
	r.send(t, bus.OutboundMessage{Media: r.media(r.write(t, "a.txt", "第一行\n看 "+r.dir+"/b.txt"))})
	if got := r.fake.texts(); !strings.Contains(got, "第一行\n看 "+hostpaths.Placeholder) {
		t.Errorf("texts=%q", got)
	}
}

func TestReplyHidesHostPaths(t *testing.T) {
	home, _ := os.UserHomeDir()
	const p = hostpaths.Placeholder
	for in, want := range map[string]string{
		"檔案在 " + home + "/x/list.txt":             "檔案在 " + p,
		"[清單](file://" + home + "/x/l.txt) 傳給你了": "清單 傳給你了",
		"MEDIA:" + home + "/w/a.pdf":              p + "\n" + sentNothing,
		"好了：/tmp/w/out.csv。":                      "好了：/tmp/w/out.csv。",
		"看 https://example.com/home/user/b.txt":      "看 https://example.com/home/user/b.txt",
		"API 是 /v1.0/bots/1/messages":             "API 是 /v1.0/bots/1/messages",
		"2026/12/18 與 A/B 測試、及/或":                 "2026/12/18 與 A/B 測試、及/或",
	} {
		r := newRig(t)
		r.send(t, bus.OutboundMessage{Content: in})
		if got := r.fake.texts(); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestGroupFileMentionsTheAsker(t *testing.T) {
	r := newRig(t)
	r.ch.RememberAsker("chat-1", "asker-id")
	r.sendAs(t, "asker-id", bus.OutboundMessage{Media: r.media(r.write(t, "a.pdf", "x"))})
	if !strings.HasPrefix(r.fake.texts(), `<m userId="asker-id">`) || r.fake.files("file") != 1 {
		t.Errorf("messages=%v", r.fake.messages)
	}
}
