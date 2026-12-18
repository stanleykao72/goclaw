package browser

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/security"
)

var refusedURLs = []string{
	"file:///etc/hosts", "FILE:///etc/hosts", " file:///etc/hosts", "data:text/html,x", "chrome://version",
	"view-source:https://93.184.216.34/", "javascript:alert(1)", "about:blank", "ftp://93.184.216.34/", "/etc/hosts", "",
	"http://127.0.0.1:1/", "http://localhost/", "http://[::1]/", "http://[::ffff:127.0.0.1]/", "http://0.0.0.0/",
	"http://169.254.169.254/latest", "http://10.0.0.1/", "http://172.16.0.1/", "http://192.168.1.1/", "http://100.64.0.1/",
	"http://x.internal/",
}

// Refused before any browser is needed.
func TestOpenAndNavigateRefuseLocalTargets(t *testing.T) {
	m := New()
	for _, u := range refusedURLs {
		if _, err := m.OpenTab(context.Background(), u); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("open %q: %v", u, err)
		}
		if err := m.Navigate(context.Background(), "x", u); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("navigate %q: %v", u, err)
		}
	}
	if err := checkURL("https://93.184.216.34/a"); err != nil {
		t.Errorf("public address refused: %v", err)
	}
}

// The proxy judges the address it connects to, so a redirect, a name that
// resolves to this machine and a tunnel are all covered.
func TestGuardProxyRefusesLocalAddresses(t *testing.T) {
	hits := 0
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; io.WriteString(w, "secret") }))
	defer local.Close()
	port := local.Listener.Addr().(*net.TCPAddr).Port
	proxyURL, err := startGuardProxy()
	if err != nil {
		t.Fatal(err)
	}
	pu, _ := url.Parse(proxyURL)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	get := func(u string) string {
		resp, err := client.Get(u)
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	for _, u := range []string{fmt.Sprintf("http://127.0.0.1:%d/", port), fmt.Sprintf("http://localhost:%d/", port), fmt.Sprintf("https://localhost:%d/", port)} {
		if got := get(u); strings.Contains(got, "secret") || hits != 0 {
			t.Errorf("%s reached this machine: %q", u, got)
		}
	}
	// An address the operator allowed goes through.
	defer security.SetOperatorAllowlistForTest("127.0.0.0/8")()
	if got := get(fmt.Sprintf("http://127.0.0.1:%d/", port)); got != "secret" {
		t.Errorf("allowed address: %q", got)
	}
}

// With a real Chrome: a page that redirects, navigates, fetches or opens a
// window to this machine gets nothing.
func TestChromeCannotReachThisMachine(t *testing.T) {
	if os.Getenv("GOCLAW_TEST_CHROME") != "1" {
		t.Skip("set GOCLAW_TEST_CHROME=1 to start (and, the first time, download) a Chrome")
	}
	var secretHits int
	secret := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { secretHits++; io.WriteString(w, "secret") }))
	defer secret.Close()
	// Served on an address that only the test allows; the secret is on another.
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	open := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, secret.URL, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<title>open</title>hello")
	}))
	open.Listener.Close()
	open.Listener = ln
	open.Start()
	defer open.Close()
	defer security.SetOperatorAllowlistForTest("::1/128")()

	m := New(WithHeadless(true))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	tab, err := m.OpenTab(ctx, open.URL)
	if err != nil || tab.Title != "open" {
		t.Fatalf("open: %+v %v", tab, err)
	}
	_ = m.Navigate(ctx, tab.TargetID, open.URL+"/redirect")
	_ = m.Navigate(ctx, tab.TargetID, open.URL)
	for _, js := range []string{
		`() => fetch("` + secret.URL + `", {mode: "no-cors"}).catch(() => "")`,
		`() => { window.open("` + secret.URL + `"); return "" }`,
		`() => { location.href = "file:///etc/hosts"; return "" }`,
		`() => { location.href = "` + secret.URL + `"; return "" }`,
	} {
		_, _ = m.Evaluate(ctx, tab.TargetID, js)
		time.Sleep(500 * time.Millisecond)
	}
	if secretHits != 0 {
		t.Errorf("%d requests reached this machine", secretHits)
	}
	if snap, err := m.Snapshot(ctx, tab.TargetID, DefaultSnapshotOptions()); err == nil && strings.HasPrefix(snap.URL, "file:") {
		t.Errorf("a local file was opened: %s", snap.URL)
	}
}
