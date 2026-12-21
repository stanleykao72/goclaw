package gateway

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A session's listener is closed even while a connection is still open: one that
// has not sent a request yet (the server waits up to 5 s before it counts as
// idle) or an event stream agy keeps open. Shutdown alone waits for them past its
// time limit and leaves them open.
func TestBridgeSessionListenerClosesHeldConnections(t *testing.T) {
	const token = "gw-token"
	started := make(chan struct{}, 1)
	stream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-r.Context().Done()
	})
	for name, hold := range map[string]func(t *testing.T, url string) net.Conn{
		"no request yet": func(t *testing.T, url string) net.Conn {
			conn, err := net.Dial("tcp", strings.TrimPrefix(strings.SplitN(url, "/mcp", 2)[0], "http://"))
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond) // until the server has taken it
			return conn
		},
		"event stream": func(t *testing.T, url string) net.Conn {
			conn, err := net.Dial("tcp", strings.TrimPrefix(strings.SplitN(url, "/mcp", 2)[0], "http://"))
			if err != nil {
				t.Fatal(err)
			}
			req, _ := http.NewRequest(http.MethodGet, url, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Accept", "text/event-stream")
			if err := req.Write(conn); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), req)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("stream: %v %v", resp, err)
			}
			<-started
			return conn
		},
	} {
		t.Run(name, func(t *testing.T) {
			for how, closeIt := range map[string]func(mgr *BridgeSessionListeners, closer func() error) error{
				"closer":   func(_ *BridgeSessionListeners, closer func() error) error { return closer() },
				"CloseAll": func(mgr *BridgeSessionListeners, _ func() error) error { mgr.CloseAll(); return nil },
			} {
				mgr := NewBridgeSessionListeners(stream, token, nil, nil)
				url, closer, err := mgr.Start(ResolvedIdentity{UserID: "u"})
				if err != nil {
					t.Fatal(err)
				}
				conn := hold(t, url)
				defer conn.Close()
				begin := time.Now()
				if err := closeIt(mgr, closer); err != nil {
					t.Errorf("%s: %v", how, err)
				}
				if took := time.Since(begin); took > 4*time.Second {
					t.Errorf("%s took %v", how, took)
				}
				// The held connection is closed by the server, cleanly or reset.
				_ = conn.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := io.Copy(io.Discard, conn); err != nil && !errors.Is(err, syscall.ECONNRESET) {
					t.Errorf("%s: the held connection is still open: %v", how, err)
				}
			}
		})
	}
}

// lockedBuffer collects log lines written from several goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// When the listener is closed with requests still being answered, the log says
// how many: their callers get no result, and what they did can be checked.
func TestBridgeSessionListenerLogsRequestsCutOff(t *testing.T) {
	const token = "gw-token"
	var logs lockedBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)

	started := make(chan struct{}, 2)
	stream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-r.Context().Done()
	})
	mgr := NewBridgeSessionListeners(stream, token, nil, nil)
	url, closer, err := mgr.Start(ResolvedIdentity{UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		<-started
	}
	if err := closer(); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); !strings.Contains(got, "requests_in_flight=2") {
		t.Errorf("the log does not say 2 requests were cut off:\n%s", got)
	}
}
