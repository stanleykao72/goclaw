package browser

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"syscall"
	"time"

	"github.com/go-rod/rod"

	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// guard.go keeps the browser off this machine and the internal network. Its
// tabs are driven by a model that reads untrusted pages, and the host has files
// and services that are only protected by being local.

// checkURL refuses what a tab may not be sent to: anything but http and https,
// and the addresses web_fetch refuses too.
func checkURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("URL not allowed: only http and https pages can be opened")
	}
	if err := tools.CheckSSRF(rawURL); err != nil {
		return fmt.Errorf("URL not allowed: %w", err)
	}
	return nil
}

// checkPage refuses to read a tab that ended up somewhere else than checkURL
// allows, by a redirect or by itself. A local Chrome cannot get a local address
// in the first place (startGuardProxy), so only the scheme matters there; for a
// remote browser this is the only check after the first URL.
func (m *Manager) checkPage(page *rod.Page) error {
	info, err := page.Info()
	if err != nil || info == nil || info.URL == "" || info.URL == "about:blank" {
		return nil // nothing loaded, or Lightpanda, which does not always say
	}
	if u, err := url.Parse(info.URL); err == nil && (u.Scheme == "chrome-error" ||
		m.remoteURL == "" && (u.Scheme == "http" || u.Scheme == "https")) {
		return nil
	}
	return checkURL(info.URL)
}

// startGuardProxy starts the proxy a local Chrome is launched with and returns
// its URL. Everything a page loads goes through it: redirects, scripts, frames,
// new windows and WebSockets. It judges the address it connects to, so a name
// that resolves to an internal address is refused as well. It does not look
// into encrypted traffic.
func startGuardProxy() (string, error) {
	dialer := &net.Dialer{Timeout: 30 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		return tools.CheckSSRF("http://" + address)
	}}
	forward := &httputil.ReverseProxy{
		Rewrite:   func(*httputil.ProxyRequest) {}, // the request already names its target
		Transport: &http.Transport{DialContext: dialer.DialContext, DisableCompression: true, IdleConnTimeout: time.Minute},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "this address cannot be opened", http.StatusBadGateway)
		},
		FlushInterval: -1,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	go func() {
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodConnect:
				tunnel(w, r, dialer)
			case r.URL.Scheme == "http" && r.URL.Host != "":
				forward.ServeHTTP(w, r)
			default:
				http.Error(w, "not a proxy request", http.StatusBadRequest)
			}
		}))
	}()
	return "http://" + ln.Addr().String(), nil
}

func tunnel(w http.ResponseWriter, r *http.Request, dialer *net.Dialer) {
	target, err := dialer.DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, "this address cannot be opened", http.StatusBadGateway)
		return
	}
	defer target.Close()
	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	var once sync.Once
	closeBoth := func() { once.Do(func() { client.Close(); target.Close() }) }
	go func() { _, _ = io.Copy(target, buffered); closeBoth() }()
	_, _ = io.Copy(client, target)
	closeBoth()
}
