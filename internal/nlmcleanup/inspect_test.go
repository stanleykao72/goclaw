package nlmcleanup

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

type fakeInspector struct {
	info map[string]FileInfo
	errs map[string]error
	got  []string
}

func (f *fakeInspector) GetInfo(_ context.Context, id string) (FileInfo, error) {
	f.got = append(f.got, id)
	if err, ok := f.errs[id]; ok {
		return FileInfo{}, err
	}
	fi, ok := f.info[id]
	if !ok {
		return FileInfo{}, &StatusError{Method: http.MethodGet, Status: 404}
	}
	return fi, nil
}

func TestInspectPointers_ClassifiesEachPointer(t *testing.T) {
	t0 := time.Date(2026, 6, 22, 10, 5, 0, 0, time.UTC)
	ins := &fakeInspector{
		info: map[string]FileInfo{
			"docInListed":   {ID: "docInListed", Name: "user-2e56b7af-Alice Secret", MimeType: mimeGoogleDoc, Created: t0, Modified: t0, Parents: []string{"FOLDER-USER"}},
			"docElsewhere":  {ID: "docElsewhere", Name: "group-d7da6079-Team", MimeType: mimeGoogleDoc, Created: t0, Modified: t0, Parents: []string{"FOLDER-GROUP"}},
			"docTrashed":    {ID: "docTrashed", Name: "weird name", MimeType: mimeGoogleDoc, Created: t0, Modified: t0, Trashed: true, Parents: []string{"FOLDER-USER"}},
			"FOLDER-USER":   {ID: "FOLDER-USER", Name: "user", Parents: []string{"FOLDER-TENANT"}},
			"FOLDER-GROUP":  {ID: "FOLDER-GROUP", Name: "group", Parents: []string{"FOLDER-TENANT"}},
			"FOLDER-TENANT": {ID: "FOLDER-TENANT", Name: "tenant-x", Parents: []string{"FOLDER-ROOT"}},
			"FOLDER-ROOT":   {ID: "FOLDER-ROOT", Name: "goclaw-memory", Parents: []string{"root"}},
		},
		errs: map[string]error{"docErr": errors.New("boom")},
	}
	rows := []PointerRow{
		{Kind: "user", ScopeID8: "2e56b7af", DocID: "docInListed"},
		{Kind: "group", ScopeID8: "d7da6079", DocID: "docElsewhere"},
		{Kind: "user", ScopeID8: "b1d19330", DocID: "docTrashed"},
		{Kind: "user", ScopeID8: "38dcb0ba", DocID: "docGone"},
		{Kind: "agent", ScopeID8: "aaaaaaaa", DocID: "docErr"},
	}
	res := InspectPointers(context.Background(), ins, rows, "FOLDER-USER")
	if len(res) != 5 {
		t.Fatalf("results = %d", len(res))
	}
	want := []struct {
		status   string
		inListed bool
		parent   string
		shape    string
	}{
		{StatusOK, true, "user", "user-<id8>-…"},
		{StatusOK, false, "tenant-x/group", "group-<id8>-…"},
		{StatusTrashed, true, "user", "other"},
		{StatusNotFound, false, "", ""},
		{StatusFailed, false, "", ""},
	}
	for i, w := range want {
		r := res[i]
		if r.Status != w.status || r.InListedFolder != w.inListed || r.ParentPath != w.parent || r.NameShape != w.shape {
			t.Errorf("row %d = %+v, want %+v", i, r, w)
		}
	}
	// Only the first six characters of a doc id ever appear in a result.
	for _, r := range res {
		if len(r.DocID6) > 6 {
			t.Errorf("DocID6 %q longer than 6", r.DocID6)
		}
	}
}

// Report text never contains a full doc id or any display name.
func TestFormatInspect_HidesFullIDsAndNames(t *testing.T) {
	res := []InspectResult{{Kind: "user", ScopeID8: "2e56b7af", DocID6: "1BebmU", Status: StatusOK, NameShape: "user-<id8>-…", ParentPath: "tenant-x/user", InListedFolder: true}}
	out := FormatInspect(res)
	if !strings.Contains(out, "1BebmU") || !strings.Contains(out, "user-<id8>-…") || strings.Contains(out, "Alice") {
		t.Fatalf("unexpected report:\n%s", out)
	}
}

// GetInfo issues exactly one GET, asks for the parents field, and 404 is
// recognisable without echoing the body.
func TestDriveClient_GetInfoIsReadOnlyAnd404IsTyped(t *testing.T) {
	d := &fakeDoer{handler: func(req *http.Request, body string) *http.Response {
		if strings.Contains(req.URL.Path, "gone") {
			return resp(404, `{"error":{"message":"File not found: SECRET"}}`)
		}
		return resp(200, `{"id":"abc","name":"user-2e56b7af-X","mimeType":"application/vnd.google-apps.document","createdTime":"2026-06-22T10:05:00Z","modifiedTime":"2026-06-22T10:06:00Z","trashed":true,"parents":["P1"]}`)
	}}
	c := newTestClient(d)
	fi, err := c.GetInfo(context.Background(), "abc")
	if err != nil || !fi.Trashed || len(fi.Parents) != 1 || fi.Parents[0] != "P1" || fi.Created.IsZero() {
		t.Fatalf("fi=%+v err=%v", fi, err)
	}
	_, err = c.GetInfo(context.Background(), "gone")
	if !IsNotFound(err) {
		t.Fatalf("err = %v, want not-found", err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error echoes the response body: %v", err)
	}
	for _, r := range d.reqs {
		if r.Method != http.MethodGet {
			t.Fatalf("GetInfo issued %s %s — must be GET only", r.Method, r.URL)
		}
		if !strings.Contains(r.URL, "parents") {
			t.Errorf("fields must include parents: %s", r.URL)
		}
	}
}

func TestRateLimitedInspector_WaitsAndHonoursContext(t *testing.T) {
	ins := &fakeInspector{info: map[string]FileInfo{"a": {ID: "a"}}}
	rl := RateLimitedInspector(ins, 1000)
	if _, err := rl.GetInfo(context.Background(), "a"); err != nil || len(ins.got) != 1 {
		t.Fatalf("err=%v calls=%v", err, ins.got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	slow := RateLimitedInspector(ins, 0.001)
	slow.GetInfo(context.Background(), "a") // first slot is immediate
	if _, err := slow.GetInfo(ctx, "a"); err == nil {
		t.Fatal("cancelled context must stop the wait")
	}
	if len(ins.got) != 2 {
		t.Fatalf("calls = %v, want the cancelled call not forwarded", ins.got)
	}
}

func TestIsNotFound_OnlyFor404(t *testing.T) {
	if IsNotFound(&StatusError{Method: "GET", Status: 403}) || IsNotFound(errors.New("x")) || IsNotFound(nil) {
		t.Fatal("IsNotFound must be true only for a 404 StatusError")
	}
	if !IsNotFound(&StatusError{Method: "GET", Status: 404}) {
		t.Fatal("404 not recognised")
	}
}

func TestListPointerRows_SelectsKindPrefixAndDocOnly(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE nlm_notebooks (tenant_id TEXT, scope_kind TEXT, scope_id TEXT, notebook_id TEXT, drive_doc_id TEXT, display_name TEXT, created_at TEXT)`,
		`INSERT INTO nlm_notebooks VALUES ('t','user','2e56b7af-aaaa-bbbb','nb1','doc-1','Alice','2026-06-22')`,
		`INSERT INTO nlm_notebooks VALUES ('t','shared','','nb3','doc-3','n','2026-06-23')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := ListPointerRows(context.Background(), db)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	if rows[0] != (PointerRow{Kind: "user", ScopeID8: "2e56b7af", DocID: "doc-1"}) || rows[1].Kind != "shared" || rows[1].ScopeID8 != "" {
		t.Fatalf("rows = %+v", rows)
	}
	db.Close()
	if _, err := ListPointerRows(context.Background(), db); err == nil {
		t.Fatal("query error must be returned")
	}
}

func TestNameShape(t *testing.T) {
	for in, want := range map[string]string{
		"user-2e56b7af-Alice": "user-<id8>-…",
		"user-2e56b7af-":      "user-<id8>-…",
		"group-d7da6079-Team": "group-<id8>-…",
		"user-2e56b7af":       "user-<id8>",
		"shared":              "shared",
		"user":                "user",
		"user-xx-y":           "other",
		"user-2e56b7afX-y":    "other",
		"Untitled document":   "other",
		"":                    "other",
	} {
		if got := NameShape(in); got != want {
			t.Errorf("NameShape(%q) = %q, want %q", in, got, want)
		}
	}
}
