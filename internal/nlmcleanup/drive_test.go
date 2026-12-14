package nlmcleanup

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type staticToken struct{}

func (staticToken) Token(context.Context) (string, error) { return "T", nil }
func (staticToken) Invalidate()                           {}

type recorded struct {
	Method, URL, Body string
}

type fakeDoer struct {
	reqs    []recorded
	handler func(req *http.Request, body string) *http.Response
}

func (f *fakeDoer) Do(req *http.Request) (*http.Response, error) {
	var body string
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		body = string(b)
	}
	f.reqs = append(f.reqs, recorded{req.Method, req.URL.String(), body})
	return f.handler(req, body), nil
}

func resp(status int, body string) *http.Response {
	// ContentLength -1 = unknown, as net/http reports for chunked bodies.
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), ContentLength: -1}
}

func newTestClient(d *fakeDoer) *DriveClient {
	c := NewDriveClient(staticToken{}, d)
	c.retryBase = time.Millisecond
	return c
}

func TestFindFolderPath_NeverCreates(t *testing.T) {
	d := &fakeDoer{handler: func(req *http.Request, body string) *http.Response {
		if req.Method != http.MethodGet {
			t.Fatalf("FindFolderPath issued %s %s — it must be read-only", req.Method, req.URL)
		}
		return resp(200, `{"files":[{"id":"f1","name":"x"}]}`)
	}}
	id, found, err := newTestClient(d).FindFolderPath(context.Background(), []string{"a", "b", "c"})
	if err != nil || !found || id != "f1" {
		t.Fatalf("id=%q found=%v err=%v", id, found, err)
	}
	if len(d.reqs) != 3 {
		t.Fatalf("requests = %d, want 3 (one lookup per level)", len(d.reqs))
	}
}

func TestFindFolderPath_MissingLevelNotFound(t *testing.T) {
	d := &fakeDoer{handler: func(req *http.Request, body string) *http.Response {
		if req.Method != http.MethodGet {
			t.Fatalf("unexpected %s", req.Method)
		}
		return resp(200, `{"files":[]}`)
	}}
	_, found, err := newTestClient(d).FindFolderPath(context.Background(), []string{"a", "b"})
	if err != nil || found {
		t.Fatalf("found=%v err=%v, want not found, no error", found, err)
	}
	if len(d.reqs) != 1 {
		t.Fatalf("requests = %d, want 1 (stop at first missing level)", len(d.reqs))
	}
}

func TestListFolder_QueryAndParsing(t *testing.T) {
	d := &fakeDoer{handler: func(req *http.Request, body string) *http.Response {
		return resp(200, `{"nextPageToken":"NP","files":[
			{"id":"a","name":"user-1-x","mimeType":"application/vnd.google-apps.document",
			 "createdTime":"2026-12-03T10:00:00.000Z","modifiedTime":"2026-12-03T10:00:01.500Z"}]}`)
	}}
	files, next, err := newTestClient(d).ListFolder(context.Background(), "FOLDER", "TOK")
	if err != nil {
		t.Fatalf("ListFolder: %v", err)
	}
	if next != "NP" || len(files) != 1 || files[0].ID != "a" {
		t.Fatalf("next=%q files=%+v", next, files)
	}
	if got := files[0].Modified.Sub(files[0].Created); got != 1500*time.Millisecond {
		t.Fatalf("timestamp parse: modified-created = %v", got)
	}
	u := d.reqs[0].URL
	for _, want := range []string{"FOLDER", "trashed", "pageToken=TOK", "pageSize=1000", "createdTime", "modifiedTime"} {
		if !strings.Contains(u, want) {
			t.Fatalf("list URL missing %q: %s", want, u)
		}
	}
}

func TestTrash_PatchesTrashedTrueOnly(t *testing.T) {
	d := &fakeDoer{handler: func(req *http.Request, body string) *http.Response { return resp(200, `{"id":"x"}`) }}
	if err := newTestClient(d).Trash(context.Background(), "FILE1"); err != nil {
		t.Fatalf("Trash: %v", err)
	}
	r := d.reqs[0]
	if r.Method != http.MethodPatch {
		t.Fatalf("method = %s, want PATCH", r.Method)
	}
	if !strings.Contains(r.URL, "/files/FILE1") {
		t.Fatalf("url = %s", r.URL)
	}
	if strings.TrimSpace(r.Body) != `{"trashed":true}` {
		t.Fatalf("body = %s, want exactly {\"trashed\":true}", r.Body)
	}
	if r.Method == http.MethodDelete {
		t.Fatal("permanent delete must never be used")
	}
}

func TestExportText_StripsNothingLeavesBOMToCaller(t *testing.T) {
	d := &fakeDoer{handler: func(req *http.Request, body string) *http.Response {
		if !strings.Contains(req.URL.Path, "/export") || !strings.Contains(req.URL.RawQuery, "text%2Fplain") {
			t.Fatalf("unexpected export request: %s", req.URL)
		}
		return resp(200, string(rune(0xFEFF)))
	}}
	text, err := newTestClient(d).ExportText(context.Background(), "F")
	if err != nil {
		t.Fatalf("ExportText: %v", err)
	}
	if !isBlank(text) {
		t.Fatalf("BOM-only export must count as blank, got %q", text)
	}
}

func TestDoer_RetriesRateLimitThenSucceeds(t *testing.T) {
	calls := 0
	d := &fakeDoer{handler: func(req *http.Request, body string) *http.Response {
		calls++
		if calls < 3 {
			return resp(403, `{"error":{"code":403,"status":"RATE_LIMIT_EXCEEDED","errors":[{"reason":"rateLimitExceeded"}]}}`)
		}
		return resp(200, `{"id":"x"}`)
	}}
	if err := newTestClient(d).Trash(context.Background(), "F"); err != nil {
		t.Fatalf("Trash: %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}

// errReader yields some bytes, then fails like a connection reset mid-body.
type errReader struct {
	data []byte
	done bool
}

func (r *errReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.ErrUnexpectedEOF
	}
	r.done = true
	return copy(p, r.data), nil
}

// MAJOR-2: a 200 whose body read fails midway must be an ERROR, never an empty
// (hence "blank") export.
func TestExportText_BodyReadErrorIsError(t *testing.T) {
	for name, body := range map[string][]byte{"partial": []byte("hel"), "zero bytes": nil} {
		d := &fakeDoer{handler: func(req *http.Request, _ string) *http.Response {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(&errReader{data: body}), Header: make(http.Header), ContentLength: -1}
		}}
		text, err := newTestClient(d).ExportText(context.Background(), "F")
		if err == nil {
			t.Fatalf("%s: read failure swallowed, got text %q", name, text)
		}
	}
}

func TestExportText_ContentLengthMismatchIsError(t *testing.T) {
	d := &fakeDoer{handler: func(req *http.Request, _ string) *http.Response {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header), ContentLength: 3}
	}}
	if text, err := newTestClient(d).ExportText(context.Background(), "F"); err == nil {
		t.Fatalf("truncated body (declared 3, got 0) accepted as %q", text)
	}
}

func TestDoer_QuotaExhaustedIsSentinelAndNotRetried(t *testing.T) {
	for _, reason := range []string{"dailyLimitExceeded", "quotaExceeded"} {
		d := &fakeDoer{handler: func(req *http.Request, _ string) *http.Response {
			return resp(403, `{"error":{"code":403,"errors":[{"reason":"`+reason+`"}]}}`)
		}}
		_, err := newTestClient(d).ExportText(context.Background(), "F")
		if !errors.Is(err, ErrQuotaExhausted) {
			t.Fatalf("%s: err = %v, want ErrQuotaExhausted", reason, err)
		}
		if len(d.reqs) != 1 {
			t.Fatalf("%s: %d requests, want 1 (no retry)", reason, len(d.reqs))
		}
	}
}

func TestNewDriveClient_DefaultHTTPClientHasTimeout(t *testing.T) {
	c := NewDriveClient(staticToken{}, nil)
	hc, ok := c.http.(*http.Client)
	if !ok || hc.Timeout <= 0 {
		t.Fatalf("default client = %#v, want *http.Client with a Timeout", c.http)
	}
	if hc == http.DefaultClient {
		t.Fatal("must not use http.DefaultClient (no timeout)")
	}
}

func TestDoer_NonRetriableErrorSurfaces(t *testing.T) {
	d := &fakeDoer{handler: func(req *http.Request, body string) *http.Response {
		return resp(403, `{"error":{"code":403,"errors":[{"reason":"insufficientFilePermissions"}]}}`)
	}}
	if err := newTestClient(d).Trash(context.Background(), "F"); err == nil {
		t.Fatal("expected error")
	}
	if len(d.reqs) != 1 {
		t.Fatalf("requests = %d, want 1 (no retry on a real permission error)", len(d.reqs))
	}
}
