package nlmingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// flakyProvisioner fails while fail==true, counting every call.
type flakyProvisioner struct {
	fail  bool
	calls int
}

func (f *flakyProvisioner) GetOrCreateScopeNotebook(ctx context.Context, tenant uuid.UUID, scopeKind, scopeID, displayName string) (string, string, error) {
	f.calls++
	if f.fail {
		return "", "", errors.New("nlm notebook create: exit status 1: Authentication expired")
	}
	return "nb-" + scopeID, "doc-" + scopeID, nil
}

// captureLogs routes slog to a buffer for the test's duration.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func breakerWorker(prov *flakyProvisioner, now *time.Time) *Worker {
	t0 := time.Now().UTC()
	p := &fakePending{
		groups: []store.PendingMessageGroup{{ChannelName: channelName, HistoryKey: "userA"}},
		byKey:  map[string][]store.PendingMessage{"userA": {dmMsg("userA", "a", t0)}},
	}
	return &Worker{
		Pending: p, Cursors: newFakeCursor(), Provisioner: prov, Docs: &fakeDocs{}, Sync: &fakeSync{},
		Tenants: &fakeTenant{t: store.MasterTenantID}, MinMessages: 1,
		FailThreshold: 3, BackoffBase: 10 * time.Minute, BackoffMax: time.Hour,
		Now: func() time.Time { return *now },
	}
}

func TestBreaker_BacksOffAfterThresholdAndLogsError(t *testing.T) {
	logs := captureLogs(t)
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	prov := &flakyProvisioner{fail: true}
	w := breakerWorker(prov, &now)

	// 3 consecutive failures, 2 min apart (the live cadence): all attempted.
	for i := 0; i < 3; i++ {
		w.sweep(context.Background())
		now = now.Add(2 * time.Minute)
	}
	if prov.calls != 3 {
		t.Fatalf("calls = %d, want 3 before the breaker opens", prov.calls)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "consecutive_failures=3") {
		t.Fatalf("expected ERROR with consecutive_failures=3, logs:\n%s", logs.String())
	}

	// Within the backoff window (10m after the 3rd failure) → skipped.
	for i := 0; i < 4; i++ {
		w.sweep(context.Background())
		now = now.Add(2 * time.Minute)
	}
	if prov.calls != 3 {
		t.Fatalf("calls = %d during backoff, want still 3", prov.calls)
	}

	// Past the window → retried once; fails again → interval doubles to 20m.
	now = now.Add(5 * time.Minute)
	w.sweep(context.Background())
	if prov.calls != 4 {
		t.Fatalf("calls = %d after backoff elapsed, want 4", prov.calls)
	}
	now = now.Add(15 * time.Minute) // < 20m
	w.sweep(context.Background())
	if prov.calls != 4 {
		t.Fatalf("calls = %d, want 4 (backoff doubled to 20m)", prov.calls)
	}
	now = now.Add(6 * time.Minute) // > 20m total
	w.sweep(context.Background())
	if prov.calls != 5 {
		t.Fatalf("calls = %d, want 5 after doubled window", prov.calls)
	}
}

func TestBreaker_SuccessResetsCounter(t *testing.T) {
	captureLogs(t)
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	prov := &flakyProvisioner{fail: true}
	w := breakerWorker(prov, &now)

	for i := 0; i < 3; i++ {
		w.sweep(context.Background())
		now = now.Add(2 * time.Minute)
	}
	// Recovery: wait out the backoff, succeed once → counter back to zero.
	prov.fail = false
	now = now.Add(15 * time.Minute)
	w.sweep(context.Background())
	if _, ok, _ := w.Cursors.Get(context.Background(), store.MasterTenantID, channelName, "userA"); !ok {
		t.Fatal("expected a successful drain after recovery")
	}

	// Fresh failures must be retried every sweep again (no leftover backoff).
	prov.fail = true
	w.Pending.(*fakePending).byKey["userA"] = []store.PendingMessage{dmMsg("userA", "b", time.Now().UTC().Add(time.Hour))}
	before := prov.calls
	for i := 0; i < 2; i++ {
		w.sweep(context.Background())
		now = now.Add(2 * time.Minute)
	}
	if prov.calls-before != 2 {
		t.Fatalf("calls after reset = %d, want 2 (no backoff yet)", prov.calls-before)
	}
}

func TestBreaker_EnvOverridesDefaults(t *testing.T) {
	t.Setenv(EnvFailThreshold, "7")
	t.Setenv(EnvBackoffBase, "30m")
	t.Setenv(EnvBackoffMax, "12h")
	w := &Worker{}
	th, base, max := w.breakerParams()
	if th != 7 || base != 30*time.Minute || max != 12*time.Hour {
		t.Fatalf("got %d/%s/%s", th, base, max)
	}
	t.Setenv(EnvFailThreshold, "junk")
	t.Setenv(EnvBackoffBase, "")
	t.Setenv(EnvBackoffMax, "-1s")
	th, base, max = w.breakerParams()
	if th != defaultFailThreshold || base != defaultBackoffBase || max != defaultBackoffMax {
		t.Fatalf("defaults not used on junk: %d/%s/%s", th, base, max)
	}
}
