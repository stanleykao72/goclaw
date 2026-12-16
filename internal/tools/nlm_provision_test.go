package tools

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/nlmdoc"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// fakeDocLibrary records the order of Doc operations and returns deterministic
// ids. Implements nlmdoc.DocLibrary.
type fakeDocLibrary struct {
	mu          sync.Mutex
	ops         []string
	ensureCalls int32
	createCalls int32
	docCounter  int32
}

func (f *fakeDocLibrary) EnsureFolder(ctx context.Context, path []string) (string, error) {
	atomic.AddInt32(&f.ensureCalls, 1)
	f.mu.Lock()
	f.ops = append(f.ops, "ensure:"+fmt.Sprint(path))
	f.mu.Unlock()
	return "folder-1", nil
}

func (f *fakeDocLibrary) CreateDoc(ctx context.Context, folderID, title, initialText string, _ nlmdoc.DocOwner) (string, error) {
	n := atomic.AddInt32(&f.createCalls, 1)
	f.mu.Lock()
	f.ops = append(f.ops, "createdoc:"+title)
	f.mu.Unlock()
	return fmt.Sprintf("doc-%d", n), nil
}

func (f *fakeDocLibrary) AppendText(ctx context.Context, docID, text string) error { return nil }

func (f *fakeDocLibrary) order() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.ops))
	copy(out, f.ops)
	return out
}

// fakeNotebookRunner records notebook ops and returns deterministic ids.
type fakeNotebookRunner struct {
	mu          sync.Mutex
	ops         []string
	createCalls int32
	addCalls    int32
	deleteCalls int32
	nbCounter   int32
	addErr      error
	createErr   error
}

func (r *fakeNotebookRunner) CreateNotebook(ctx context.Context, title string) (string, error) {
	n := atomic.AddInt32(&r.createCalls, 1)
	r.mu.Lock()
	r.ops = append(r.ops, "nbcreate:"+title)
	r.mu.Unlock()
	if r.createErr != nil {
		return "", r.createErr
	}
	return fmt.Sprintf("nb-%d", n), nil
}

func (r *fakeNotebookRunner) AddDriveSource(ctx context.Context, notebookID, driveDocID string) error {
	atomic.AddInt32(&r.addCalls, 1)
	r.mu.Lock()
	r.ops = append(r.ops, "sourceadd:"+notebookID+"/"+driveDocID)
	r.mu.Unlock()
	return r.addErr
}

func (r *fakeNotebookRunner) DeleteNotebook(ctx context.Context, notebookID string) error {
	atomic.AddInt32(&r.deleteCalls, 1)
	r.mu.Lock()
	r.ops = append(r.ops, "nbdelete:"+notebookID)
	r.mu.Unlock()
	return nil
}

func (r *fakeNotebookRunner) SourceSync(ctx context.Context, notebookID string) error {
	r.mu.Lock()
	r.ops = append(r.ops, "sourcesync:"+notebookID)
	r.mu.Unlock()
	return nil
}

func newProvisioner(st store.NotebookPointerStore, docs *fakeDocLibrary, nb *fakeNotebookRunner) *NotebookProvisioner {
	return NewNotebookProvisioner(st, docs, nb, "goclaw-memory-test")
}

func TestGetOrCreate_MissCreatesInOrder(t *testing.T) {
	st := newFakePointerStore()
	docs := &fakeDocLibrary{}
	nb := &fakeNotebookRunner{}
	p := newProvisioner(st, docs, nb)

	ctx := store.WithTenantSlug(dmCtx(), "esmith")
	nbID, docID, err := p.GetOrCreateScopeNotebook(ctx, testTenant(), store.ScopeKindUser, "user-777", "王小明")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if nbID != "nb-1" || docID != "doc-1" {
		t.Fatalf("got nb=%q doc=%q, want nb-1/doc-1", nbID, docID)
	}

	// Verify creation ORDER: folder → doc → nbcreate → sourceadd.
	docOps := docs.order()
	if len(docOps) != 2 || docOps[0][:6] != "ensure" || docOps[1][:9] != "createdoc" {
		t.Fatalf("doc ops order = %v, want [ensure..., createdoc...]", docOps)
	}
	nb.mu.Lock()
	nbOps := append([]string(nil), nb.ops...)
	nb.mu.Unlock()
	if len(nbOps) != 2 || nbOps[0][:8] != "nbcreate" || nbOps[1][:9] != "sourceadd" {
		t.Fatalf("nb ops order = %v, want [nbcreate, sourceadd]", nbOps)
	}

	// Pointer persisted.
	got, ok, _ := st.Get(ctx, testTenant(), store.ScopeKindUser, "user-777")
	if !ok {
		t.Fatal("pointer not persisted")
	}
	if got.NotebookID != "nb-1" || got.DriveDocID != "doc-1" || got.DisplayName != "王小明" {
		t.Fatalf("pointer = %+v", got)
	}
	if st.inserted != 1 {
		t.Fatalf("inserted = %d, want 1", st.inserted)
	}
}

func TestGetOrCreate_HitReturnsExistingNoCreate(t *testing.T) {
	st := newFakePointerStore()
	tenant := testTenant()
	st.rows[ptrKey(tenant, store.ScopeKindShared, "")] = store.NotebookPointer{
		TenantID: tenant, ScopeKind: store.ScopeKindShared, NotebookID: "nb-existing", DriveDocID: "doc-existing",
	}
	docs := &fakeDocLibrary{}
	nb := &fakeNotebookRunner{}
	p := newProvisioner(st, docs, nb)

	nbID, docID, err := p.GetOrCreateScopeNotebook(dmCtx(), tenant, store.ScopeKindShared, "", "")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if nbID != "nb-existing" || docID != "doc-existing" {
		t.Fatalf("got nb=%q doc=%q, want existing", nbID, docID)
	}
	// Nothing created.
	if docs.ensureCalls != 0 || docs.createCalls != 0 {
		t.Fatalf("doc creation happened on a hit: ensure=%d create=%d", docs.ensureCalls, docs.createCalls)
	}
	if nb.createCalls != 0 {
		t.Fatalf("notebook created on a hit: %d", nb.createCalls)
	}
}

func TestGetOrCreate_AddSourceFailureCleansUp(t *testing.T) {
	st := newFakePointerStore()
	docs := &fakeDocLibrary{}
	nb := &fakeNotebookRunner{addErr: fmt.Errorf("nlm down")}
	p := newProvisioner(st, docs, nb)

	_, _, err := p.GetOrCreateScopeNotebook(dmCtx(), testTenant(), store.ScopeKindUser, "user-777", "")
	if err == nil {
		t.Fatal("expected error when source add fails")
	}
	// Our orphan notebook must be deleted.
	if nb.deleteCalls != 1 {
		t.Fatalf("delete calls = %d, want 1 (cleanup orphan)", nb.deleteCalls)
	}
	// No pointer persisted.
	if _, ok, _ := st.Get(context.Background(), testTenant(), store.ScopeKindUser, "user-777"); ok {
		t.Fatal("pointer must not persist when source add fails")
	}
}

// A notebook-create failure (e.g. rejected nlm auth) must NOT leave any Drive
// Doc behind: the notebook is created before the Doc, so every failed round
// of a broken nlm login costs zero Docs (was: one blank Doc per round).
// ctxDeleteRunner records whether DeleteNotebook saw an already-cancelled ctx.
type ctxDeleteRunner struct {
	fakeNotebookRunner
	deleteCtxErr error
	hasDeadline  bool
}

func (r *ctxDeleteRunner) DeleteNotebook(ctx context.Context, notebookID string) error {
	r.deleteCtxErr = ctx.Err()
	_, r.hasDeadline = ctx.Deadline()
	return r.fakeNotebookRunner.DeleteNotebook(ctx, notebookID)
}

// cancellingDocs cancels the caller's ctx inside CreateDoc (a timeout/shutdown
// during the Drive call) and fails.
type cancellingDocs struct {
	fakeDocLibrary
	cancel context.CancelFunc
}

func (d *cancellingDocs) CreateDoc(ctx context.Context, folderID, title, initialText string, _ nlmdoc.DocOwner) (string, error) {
	d.cancel()
	return "", ctx.Err()
}

// MINOR-7: the notebook cleanup after a CreateDoc failure must not reuse the
// (now cancelled) request ctx, or the delete fails and the notebook leaks.
func TestGetOrCreate_CreateDocFailureDeletesNotebookWithFreshContext(t *testing.T) {
	st := newFakePointerStore()
	ctx, cancel := context.WithCancel(dmCtx())
	docs := &cancellingDocs{cancel: cancel}
	nb := &ctxDeleteRunner{}
	p := NewNotebookProvisioner(st, docs, nb, "goclaw-memory-test")

	if _, _, err := p.GetOrCreateScopeNotebook(ctx, testTenant(), store.ScopeKindUser, "user-777", ""); err == nil {
		t.Fatal("expected error when CreateDoc fails")
	}
	if atomic.LoadInt32(&nb.deleteCalls) != 1 {
		t.Fatalf("DeleteNotebook calls = %d, want 1", nb.deleteCalls)
	}
	if nb.deleteCtxErr != nil {
		t.Fatalf("DeleteNotebook got a dead ctx (%v): the notebook would leak", nb.deleteCtxErr)
	}
	if !nb.hasDeadline {
		t.Fatal("cleanup ctx must carry its own short timeout")
	}
}

func TestGetOrCreate_NotebookCreateFailureLeavesNoDoc(t *testing.T) {
	st := newFakePointerStore()
	docs := &fakeDocLibrary{}
	nb := &fakeNotebookRunner{createErr: fmt.Errorf("nlm auth expired")}
	p := newProvisioner(st, docs, nb)

	for i := 0; i < 3; i++ {
		if _, _, err := p.GetOrCreateScopeNotebook(dmCtx(), testTenant(), store.ScopeKindUser, "user-777", ""); err == nil {
			t.Fatal("expected error when notebook create fails")
		}
	}
	if docs.createCalls != 0 {
		t.Fatalf("CreateDoc calls = %d, want 0 (no Doc may be created before the notebook exists)", docs.createCalls)
	}
	if _, ok, _ := st.Get(context.Background(), testTenant(), store.ScopeKindUser, "user-777"); ok {
		t.Fatal("pointer must not persist when notebook create fails")
	}
}

type ownerCapturingDocs struct {
	fakeDocLibrary
	owner nlmdoc.DocOwner
}

func (d *ownerCapturingDocs) CreateDoc(ctx context.Context, folderID, title, initialText string, owner nlmdoc.DocOwner) (string, error) {
	d.owner = owner
	return "doc-new", nil
}

// The Doc library gets the full scope identity and a live view of the tenant's
// pointers, so it can refuse a Doc another scope already uses.
func TestGetOrCreate_PassesOwnerAndPointerViewToDocLibrary(t *testing.T) {
	st := newFakePointerStore()
	if _, err := st.Create(context.Background(), store.NotebookPointer{TenantID: testTenant(), ScopeKind: store.ScopeKindUser, ScopeID: "other", DriveDocID: "doc-held"}); err != nil {
		t.Fatal(err)
	}
	docs := &ownerCapturingDocs{}
	p := NewNotebookProvisioner(st, docs, &fakeNotebookRunner{}, "goclaw-memory-test")
	if _, _, err := p.GetOrCreateScopeNotebook(dmCtx(), testTenant(), store.ScopeKindUser, "user-777", ""); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	o := docs.owner
	if o.Tenant != testTenantUUID || o.ScopeKind != store.ScopeKindUser || o.ScopeID != "user-777" {
		t.Fatalf("owner = %+v", o)
	}
	for docID, want := range map[string]bool{"doc-held": true, "doc-free": false} {
		got, err := o.Referenced(context.Background(), docID)
		if err != nil || got != want {
			t.Fatalf("Referenced(%s) = %v, %v, want %v", docID, got, err, want)
		}
	}
}

// When the Doc was created but a later step fails, the notebook is cleaned up
// and the retry reuses the same Doc (CreateDoc is name-idempotent), so the
// failure never accumulates Docs. The fake models that idempotency.
type idempotentDocLibrary struct{ fakeDocLibrary }

func (f *idempotentDocLibrary) CreateDoc(ctx context.Context, folderID, title, initialText string, _ nlmdoc.DocOwner) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.docCounter == 0 {
		f.docCounter++
		f.createCalls++
	}
	f.ops = append(f.ops, "createdoc:"+title)
	return "doc-1", nil
}

func TestGetOrCreate_AddSourceFailureDoesNotAccumulateDocs(t *testing.T) {
	st := newFakePointerStore()
	docs := &idempotentDocLibrary{}
	nb := &fakeNotebookRunner{addErr: fmt.Errorf("nlm down")}
	p := NewNotebookProvisioner(st, docs, nb, "goclaw-memory-test")

	for i := 0; i < 3; i++ {
		if _, _, err := p.GetOrCreateScopeNotebook(dmCtx(), testTenant(), store.ScopeKindUser, "user-777", ""); err == nil {
			t.Fatal("expected error when source add fails")
		}
	}
	if docs.createCalls != 1 {
		t.Fatalf("distinct Docs = %d, want 1 across 3 failed rounds", docs.createCalls)
	}
	if nb.deleteCalls != 3 {
		t.Fatalf("notebook deletes = %d, want 3 (one cleanup per failed round)", nb.deleteCalls)
	}
}

func TestGetOrCreate_RaceOnlyOneWins(t *testing.T) {
	st := newFakePointerStore()
	docs := &fakeDocLibrary{}
	nb := &fakeNotebookRunner{}
	p := newProvisioner(st, docs, nb)
	ctx := store.WithTenantSlug(dmCtx(), "esmith")

	const goroutines = 8
	var wg sync.WaitGroup
	results := make([]string, goroutines)
	errs := make([]error, goroutines)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			nbID, _, err := p.GetOrCreateScopeNotebook(ctx, testTenant(), store.ScopeKindGroup, "chat-race", "群")
			results[idx] = nbID
			errs[idx] = err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d errored: %v", i, err)
		}
	}
	// All callers must agree on the SAME winning notebook id.
	winner := results[0]
	for i, r := range results {
		if r != winner {
			t.Fatalf("goroutine %d got %q, winner is %q — race produced divergent results", i, r, winner)
		}
	}
	// Exactly one pointer row materialised regardless of concurrency.
	if st.inserted != 1 {
		t.Fatalf("inserted = %d, want exactly 1", st.inserted)
	}
	// Losers must have cleaned up their orphan notebooks. With N racers, at
	// most one notebook survives; deletes == (notebooks created - 1).
	created := int(nb.createCalls)
	if int(nb.deleteCalls) != created-1 {
		t.Fatalf("deletes = %d, created = %d, want deletes == created-1 (orphan cleanup)", nb.deleteCalls, created)
	}
}

// TestExtractNotebookID locks the fix for the live Phase-2.3 bug where the whole
// `nlm notebook create` banner was returned as the notebook id (then passed to
// source add / delete → exit 1/2 → orphan notebooks).
func TestExtractNotebookID(t *testing.T) {
	cases := []struct{ in, want string }{
		{"✓ Created notebook: user-2e56b7af-高玉明\n  ID: b72e6774-aeef-4fa6-841a-18ad8cf3321f\n", "b72e6774-aeef-4fa6-841a-18ad8cf3321f"},
		{"b0dbfb3d-4c18-4006-a01a-a4e09abf597f", "b0dbfb3d-4c18-4006-a01a-a4e09abf597f"},
		{"no id here", ""},
	}
	for _, c := range cases {
		if got := extractNotebookID(c.in); got != c.want {
			t.Fatalf("extractNotebookID(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

// remember_shared / remember_agent share the provisioner with the ingest worker,
// so a rejected nlm login must fail soft AND leave no blank Doc for either tool,
// no matter how often the agent retries.
func TestNotebookRemember_NotebookCreateFailureCreatesNoDoc(t *testing.T) {
	for _, kind := range []string{store.ScopeKindShared, store.ScopeKindAgent} {
		docs := &curateDocs{}
		runner := &curateRunner{createErr: fmt.Errorf("exit status 1: Authentication expired")}
		tool := newRememberTool(kind, docs, runner)
		ctx := store.WithMemoryMode(identityCtx(), store.MemoryModeNotebook)
		for i := 0; i < 3; i++ {
			res := tool.Execute(ctx, map[string]any{"content": "x"})
			if res.IsError || res.ForLLM != rememberFailSoft {
				t.Fatalf("%s: want fail-soft, got err=%v msg=%q", kind, res.IsError, res.ForLLM)
			}
		}
		if docs.creates != 0 {
			t.Fatalf("%s: CreateDoc calls = %d, want 0", kind, docs.creates)
		}
		if len(docs.appendCalls()) != 0 {
			t.Fatalf("%s: unexpected append", kind)
		}
	}
}

// An auth-looking nlm failure must surface as an explicit ERROR (not just WARN)
// so a dead login is visible in the logs; a non-auth failure must not.
func TestGetOrCreate_AuthFailureLogsErrorLine(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	run := func(createErr error, addErr error) string {
		buf.Reset()
		p := newProvisioner(newFakePointerStore(), &fakeDocLibrary{}, &fakeNotebookRunner{createErr: createErr, addErr: addErr})
		_, _, err := p.GetOrCreateScopeNotebook(dmCtx(), testTenant(), store.ScopeKindUser, "user-777", "")
		if err == nil {
			t.Fatal("expected error")
		}
		return buf.String()
	}

	out := run(fmt.Errorf("nlm notebook create: exit status 1: Authentication expired"), nil)
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "nlm auth rejected") {
		t.Fatalf("create: want ERROR 'nlm auth rejected', got: %s", out)
	}
	out = run(nil, fmt.Errorf("nlm source add: exit status 1: cookies have expired"))
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "nlm auth rejected") {
		t.Fatalf("add source: want ERROR 'nlm auth rejected', got: %s", out)
	}
	out = run(fmt.Errorf("nlm notebook create: exit status 1: quota exceeded"), nil)
	if strings.Contains(out, "nlm auth rejected") {
		t.Fatalf("non-auth failure must not claim auth rejection: %s", out)
	}
}
