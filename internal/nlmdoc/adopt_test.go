package nlmdoc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

// memDoc is one Google Doc in the in-memory Drive.
type memDoc struct {
	ID    string
	Name  string
	Props map[string]string
}

// memDrive serves the three calls CreateDoc makes: files.list (by name or by
// appProperties, oldest first), the multipart create, and the metadata PATCH.
// docs is kept in creation order.
type memDrive struct {
	docs []*memDoc
	// stalePatch makes PATCHed properties invisible to later reads, as a
	// lagging search index would.
	stalePatch bool
}

func (m *memDrive) handle(req *http.Request, body string) (*http.Response, error) {
	switch req.Method {
	case http.MethodGet:
		q := req.URL.Query().Get("q")
		var files []map[string]any
		for _, d := range m.docs {
			if !d.matches(q) {
				continue
			}
			files = append(files, map[string]any{"id": d.ID, "name": d.Name, "appProperties": d.Props})
			if req.URL.Query().Get("pageSize") == "1" {
				break
			}
		}
		b, _ := json.Marshal(map[string]any{"files": files})
		return jsonResp(200, string(b)), nil
	case http.MethodPost:
		var meta struct {
			Name  string            `json:"name"`
			Props map[string]string `json:"appProperties"`
		}
		start := strings.Index(body, "{")
		if err := json.NewDecoder(strings.NewReader(body[start:])).Decode(&meta); err != nil {
			return nil, err
		}
		d := &memDoc{ID: fmt.Sprintf("doc%d", len(m.docs)+1), Name: meta.Name, Props: meta.Props}
		m.docs = append(m.docs, d)
		return jsonResp(200, `{"id":"`+d.ID+`"}`), nil
	case http.MethodPatch:
		var meta struct {
			Props map[string]string `json:"appProperties"`
		}
		if err := json.Unmarshal([]byte(body), &meta); err != nil {
			return nil, err
		}
		for _, d := range m.docs {
			if strings.HasSuffix(req.URL.Path, "/"+d.ID) {
				if !m.stalePatch {
					d.Props = meta.Props
				}
				return jsonResp(200, `{"id":"`+d.ID+`"}`), nil
			}
		}
		return jsonResp(404, `{}`), nil
	}
	return nil, fmt.Errorf("unexpected method %s", req.Method)
}

// matches evaluates the name and appProperties terms of a query.
func (d *memDoc) matches(q string) bool {
	if strings.Contains(q, "name = ") && !strings.Contains(q, "name = "+driveQuote(d.Name)) {
		return false
	}
	want := strings.Count(q, "appProperties has")
	for k, v := range d.Props {
		if strings.Contains(q, "appProperties has { key="+driveQuote(k)+" and value="+driveQuote(v)+" }") {
			want--
		}
	}
	return want == 0
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u
}

func noPointers(context.Context, string) (bool, error) { return false, nil }

func pointersTo(ids ...string) func(context.Context, string) (bool, error) {
	return func(_ context.Context, id string) (bool, error) {
		for _, x := range ids {
			if x == id {
				return true, nil
			}
		}
		return false, nil
	}
}

func owner(scopeID string) DocOwner {
	return DocOwner{Tenant: "11111111-1111-1111-1111-111111111111", ScopeKind: "user", ScopeID: scopeID, Referenced: noPointers}
}

const clashTitle = "user-aaaaaaaa-Sam"

func mustCreate(t *testing.T, lib *DriveDocLibrary, o DocOwner) string {
	t.Helper()
	id, err := lib.CreateDoc(context.Background(), "folderA", clashTitle, "", o)
	if err != nil {
		t.Fatalf("CreateDoc: %v", err)
	}
	return id
}

// Two scopes can share a title (same id prefix and display name). Each must get
// its own Doc, and each must find its own again.
func TestCreateDoc_SameTitleDifferentScopesDoNotShare(t *testing.T) {
	m := &memDrive{}
	lib := newLib(&fakeDoer{handler: m.handle})
	a := mustCreate(t, lib, owner("aaaaaaaa-1"))
	b := mustCreate(t, lib, owner("aaaaaaaa-2"))
	if a == b {
		t.Fatalf("second scope reused the first scope's Doc %q", a)
	}
	// The second scope's Doc is not the oldest of the title; it is still found.
	if got := mustCreate(t, lib, owner("aaaaaaaa-2")); got != b {
		t.Fatalf("retry = %q, want %q", got, b)
	}
	if len(m.docs) != 2 {
		t.Fatalf("docs = %d, want 2", len(m.docs))
	}
}

func TestCreateDoc_UnmarkedDocAdoptedOnlyWhenUnreferenced(t *testing.T) {
	m := &memDrive{docs: []*memDoc{{ID: "old", Name: clashTitle}}}
	lib := newLib(&fakeDoer{handler: m.handle})

	held := owner("aaaaaaaa-2")
	held.Referenced = pointersTo("old")
	if got := mustCreate(t, lib, held); got == "old" {
		t.Fatal("adopted a Doc another pointer references")
	}
	if m.docs[0].Props != nil {
		t.Fatalf("marked a referenced Doc: %v", m.docs[0].Props)
	}

	m = &memDrive{docs: []*memDoc{{ID: "old", Name: clashTitle}}}
	lib = newLib(&fakeDoer{handler: m.handle})
	if got := mustCreate(t, lib, owner("aaaaaaaa-1")); got != "old" {
		t.Fatalf("unreferenced unmarked Doc not adopted: %q", got)
	}
	if len(m.docs[0].Props) != 3 {
		t.Fatalf("adopted Doc not marked: %v", m.docs[0].Props)
	}
	if got := mustCreate(t, lib, owner("aaaaaaaa-2")); got == "old" {
		t.Fatal("second scope adopted the marked Doc")
	}
}

// Retries after a later failure must not pile up Docs, also when the oldest of
// the title belongs to someone else.
func TestCreateDoc_RetriesDoNotAccumulate(t *testing.T) {
	m := &memDrive{docs: []*memDoc{{ID: "old", Name: clashTitle}}}
	lib := newLib(&fakeDoer{handler: m.handle})
	o := owner("aaaaaaaa-2")
	o.Referenced = pointersTo("old")
	for range 3 {
		mustCreate(t, lib, o)
	}
	if len(m.docs) != 2 {
		t.Fatalf("docs = %d, want 2 (the other scope's and one of ours)", len(m.docs))
	}
}

// Within one process a Doc is handed to one scope only, even before Drive
// shows the mark.
func TestCreateDoc_AdoptedDocNotHandedOutTwice(t *testing.T) {
	m := &memDrive{docs: []*memDoc{{ID: "old", Name: clashTitle}}, stalePatch: true}
	lib := newLib(&fakeDoer{handler: m.handle})
	if got := mustCreate(t, lib, owner("aaaaaaaa-1")); got != "old" {
		t.Fatalf("first = %q, want old", got)
	}
	if got := mustCreate(t, lib, owner("aaaaaaaa-1")); got != "old" {
		t.Fatalf("same scope = %q, want old", got)
	}
	if got := mustCreate(t, lib, owner("aaaaaaaa-2")); got == "old" {
		t.Fatal("second scope got the same Doc")
	}
}

// The cleanup tool keeps only the oldest Doc of a title, so a younger unmarked
// one must never be adopted: it could be trashed during the adoption window.
func TestCreateDoc_NeverAdoptsAYoungerUnmarkedDoc(t *testing.T) {
	first := owner("aaaaaaaa-1")
	m := &memDrive{docs: []*memDoc{{ID: "old", Name: clashTitle, Props: first.properties()}, {ID: "young", Name: clashTitle}}}
	lib := newLib(&fakeDoer{handler: m.handle})
	if got := mustCreate(t, lib, owner("aaaaaaaa-2")); got == "old" || got == "young" {
		t.Fatalf("adopted %q, want a new Doc", got)
	}
}

func TestCreateDoc_PointerLookupErrorCreatesNothing(t *testing.T) {
	m := &memDrive{docs: []*memDoc{{ID: "old", Name: clashTitle}}}
	lib := newLib(&fakeDoer{handler: m.handle})
	o := owner("aaaaaaaa-1")
	o.Referenced = func(context.Context, string) (bool, error) { return false, errors.New("db down") }
	if _, err := lib.CreateDoc(context.Background(), "folderA", clashTitle, "", o); err == nil {
		t.Fatal("expected error")
	}
	if len(m.docs) != 1 {
		t.Fatalf("docs = %d, want 1", len(m.docs))
	}
}

// Both lookups are limited to the account's own files; the title lookup asks
// for the oldest, which the cleanup tool's keep rule relies on.
func TestCreateDoc_LookupsOwnFilesOldestFirst(t *testing.T) {
	doer := &fakeDoer{handler: (&memDrive{}).handle}
	mustCreate(t, newLib(doer), owner("aaaaaaaa-1"))
	var byName int
	for _, r := range doer.reqs {
		if r.Method != http.MethodGet {
			continue
		}
		u := mustURL(t, r.URL)
		q := u.Query().Get("q")
		for _, want := range []string{"'me' in owners", "trashed = false", "'folderA' in parents"} {
			if !strings.Contains(q, want) {
				t.Fatalf("lookup lacks %q: %s", want, q)
			}
		}
		if strings.Contains(q, "name = ") && !strings.Contains(q, "appProperties has") {
			byName++
			if got := u.Query().Get("orderBy"); got != "createdTime" {
				t.Fatalf("orderBy = %q, want createdTime", got)
			}
		}
	}
	if byName != 1 {
		t.Fatalf("title lookups = %d, want 1", byName)
	}
}

// Drive allows 124 bytes of UTF-8 per property, key and value together.
func TestDocOwnerProperties_FitDriveLimit(t *testing.T) {
	for _, id := range []string{"", strings.Repeat("x", 500), strings.Repeat("群", 100)} {
		p := owner(id).properties()
		var keys []string
		for k, v := range p {
			keys = append(keys, k)
			if v == "" || len(k)+len(v) > 124 || !utf8.ValidString(v) {
				t.Fatalf("scope %q: property %s=%q out of bounds", id, k, v)
			}
		}
		sort.Strings(keys)
		if len(keys) != 3 {
			t.Fatalf("keys = %v", keys)
		}
	}
	if owner("a").properties()["goclaw_scope"] == owner("b").properties()["goclaw_scope"] {
		t.Fatal("different scope ids share a value")
	}
}
