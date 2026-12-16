package cmd

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// blockingScheduler models a curation turn that is still running when the stop
// signal arrives: Schedule returns a channel that never delivers on its own.
// It closes `started` once the run is in flight.
type blockingScheduler struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingScheduler) Schedule(ctx context.Context, lane string, req agent.RunRequest) <-chan scheduler.RunOutcome {
	b.once.Do(func() { close(b.started) })
	return make(chan scheduler.RunOutcome) // never delivers
}

// Spec: gateway-upstream-sync > Curation stops cleanly in the upstream shutdown flow.
// A stop signal during an in-flight curation run must (a) return in bounded time
// and (b) leave every pending message of the group in place (pending rows are
// deleted only after the curated result is written).
func TestCurationStop_InFlightRun_ReturnsAndKeepsPending(t *testing.T) {
	cfg := newTestCfg()
	msgs := mkMsgs("g1", 10)
	pending := &fakePendingStore{
		groups: []store.PendingMessageGroup{{ChannelName: "lineworks", HistoryKey: "g1", MessageCount: 10}},
		byKey:  map[string][]store.PendingMessage{keyOf("lineworks", "g1"): msgs},
	}
	sched := &blockingScheduler{started: make(chan struct{})}
	s := newTestSweeper(cfg, pending, sched)

	// Mimic the poll loop: one sweep in flight, tracked by the sweeper's WaitGroup.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.sweep(s.ctx)
	}()
	select {
	case <-sched.started:
	case <-time.After(2 * time.Second):
		t.Fatal("curation run never started")
	}

	stopped := make(chan struct{})
	go func() {
		s.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop() did not return while a curation run was in flight (shutdown would hang up to curationRunTimeout)")
	}

	if len(pending.deleted) != 0 {
		t.Fatalf("pending was deleted on an aborted curation run: %d DeleteByIDs call(s)", len(pending.deleted))
	}
	if got := len(pending.byKey[keyOf("lineworks", "g1")]); got != 10 {
		t.Fatalf("pending lost on stop: %d of 10 remain", got)
	}
}

// Spec: same requirement, completed-run side: when the run finishes before the
// stop, the pending rows are trimmed after the curated result exists, and a
// later Stop() returns cleanly.
func TestCurationStop_CompletedRun_TrimmedAfterResult(t *testing.T) {
	cfg := newTestCfg() // KeepRecent = 3
	pending := &fakePendingStore{
		groups: []store.PendingMessageGroup{{ChannelName: "lineworks", HistoryKey: "g1", MessageCount: 10}},
		byKey:  map[string][]store.PendingMessage{keyOf("lineworks", "g1"): mkMsgs("g1", 10)},
	}
	sched := &fakeScheduler{outcome: scheduler.RunOutcome{Result: &agent.RunResult{}}}
	curatorWrites(t, cfg, sched, "g1")
	s := newTestSweeper(cfg, pending, sched)

	// The run finishes BEFORE the stop signal (a stop that arrives mid-result is
	// the aborted case covered above and must not trim).
	s.sweep(s.ctx)
	s.Stop()

	if len(sched.captured) != 1 {
		t.Fatalf("expected the curation run to have executed once, got %d", len(sched.captured))
	}
	// Either still pending or trimmed-after-result; here the run succeeded, so trimmed to KeepRecent.
	if got := len(pending.byKey[keyOf("lineworks", "g1")]); got != 3 {
		t.Fatalf("expected 3 pending after a completed run (keep recent), got %d", got)
	}
}

// Spec: the curation stop is part of the upstream shutdown sequence: it runs
// after the heartbeat stop and before the task ticker stop (same relative order
// as the pre-upgrade flow), and before the scheduler drains.
func TestRunShutdownSequence_StopsCurationInOrder(t *testing.T) {
	var events []string
	rec := func(e string) func() { return func() { events = append(events, e) } }
	runShutdownSequence(shutdownHooks{
		broadcastShutdown: rec("broadcast"),
		markDraining:      rec("markDraining"),
		stopCron:          rec("stopCron"),
		stopHeartbeat:     rec("stopHeartbeat"),
		stopCuration:      rec("stopCuration"),
		stopTaskTicker:    rec("stopTaskTicker"),
		stopScheduler:     rec("stopScheduler"),
		stopChannels:      rec("stopChannels"),
	})
	want := []string{"broadcast", "markDraining", "stopCron", "stopHeartbeat", "stopCuration", "stopTaskTicker", "stopScheduler", "stopChannels"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("shutdown order = %v, want %v", events, want)
	}
}
