package http

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestPublicURLFunc(t *testing.T) {
	// t.TempDir may live under a denied prefix such as /home.
	workspace := t.TempDir()
	if hasDeniedFilePrefix(workspace) {
		t.Skip("temp dir is under a denied prefix")
	}
	file := filepath.Join(workspace, "圖 1.png")
	outside := filepath.Join(t.TempDir(), "secret.txt")
	for _, p := range []string{file, outside} {
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(workspace, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	h := NewFilesHandler(workspace, "")

	got, ok := h.PublicURLFunc("https://gw.example.com/base/")(file)
	if !ok {
		t.Fatal("workspace file must get a URL")
	}
	u, err := url.Parse(got)
	if err != nil || u.Scheme != "https" || u.Host != "gw.example.com" {
		t.Fatalf("url = %q (%v)", got, err)
	}

	// The link works without credentials, through the real route.
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	http.StripPrefix("/base", mux).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "data" {
		t.Errorf("GET %s = %d %q", u.RequestURI(), rec.Code, rec.Body.String())
	}

	refused := map[string]struct{ base, path string }{
		"no base URL":         {"", file},
		"http base URL":       {"http://gw.example.com", file},
		"outside workspace":   {"https://gw.example.com", outside},
		"symlink to outside":  {"https://gw.example.com", link},
		"missing file":        {"https://gw.example.com", filepath.Join(workspace, "nope")},
		"directory":           {"https://gw.example.com", workspace},
		"relative path":       {"https://gw.example.com", "x.png"},
		"path with traversal": {"https://gw.example.com", workspace + "/../x"},
	}
	for name, tc := range refused {
		if got, ok := h.PublicURLFunc(tc.base)(tc.path); ok {
			t.Errorf("%s: got %q, want no URL", name, got)
		}
	}
}
