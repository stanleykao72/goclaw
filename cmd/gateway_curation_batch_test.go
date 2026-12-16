package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// numberedMsgs returns n messages whose bodies are "<m000>", "<m001>", ...,
// each padded to about pad bytes.
func numberedMsgs(n, pad int) []store.PendingMessage {
	msgs := mkMsgs("g1", n)
	for i := range msgs {
		msgs[i].Body = fmt.Sprintf("<m%03d>%s", i, strings.Repeat("x", pad))
	}
	return msgs
}

func batchFixture(t *testing.T, msgs []store.PendingMessage, batchSize, maxBatches int) (*config.Config, *fakePendingStore, *fakeScheduler) {
	t.Helper()
	cfg := newTestCfg()
	cfg.Channels.GroupCuration.KeepRecent = 40
	cfg.Channels.GroupCuration.BatchSize = batchSize
	cfg.Channels.GroupCuration.MaxBatches = maxBatches
	pending := &fakePendingStore{byKey: map[string][]store.PendingMessage{keyOf("lineworks", "g1"): msgs}}
	sched := &fakeScheduler{outcome: scheduler.RunOutcome{Result: &agent.RunResult{}}}
	curatorWrites(t, cfg, sched, "g1")
	return cfg, pending, sched
}

// sentIn reports which message numbers each scheduled run carried.
func sentIn(sched *fakeScheduler, total int) []string {
	var out []string
	for _, req := range sched.captured {
		first, last, n := -1, -1, 0
		for i := range total {
			if strings.Contains(req.Message, fmt.Sprintf("<m%03d>", i)) {
				if first < 0 {
					first = i
				}
				last, n = i, n+1
			}
		}
		out = append(out, fmt.Sprintf("%d-%d(%d)", first, last, n))
	}
	return out
}

func remaining(p *fakePendingStore) []store.PendingMessage { return p.byKey[keyOf("lineworks", "g1")] }

func TestCurateGroup_Batches(t *testing.T) {
	msgs := numberedMsgs(402, 0)
	cfg, pending, sched := batchFixture(t, msgs, 100, 5)
	newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

	want := []string{"0-99(100)", "100-199(100)", "200-299(100)", "300-399(100)", "400-401(2)"}
	if got := sentIn(sched, 402); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("batches = %v, want %v", got, want)
	}
	// Each batch trims only its own messages; the newest 40 stay.
	var sizes []int
	for _, ids := range pending.deleted {
		sizes = append(sizes, len(ids))
	}
	if fmt.Sprint(sizes) != fmt.Sprint([]int{100, 100, 100, 62}) {
		t.Fatalf("deleted per batch = %v", sizes)
	}
	left := remaining(pending)
	if len(left) != 40 || left[0].ID != msgs[362].ID {
		t.Fatalf("kept %d messages starting at the wrong place", len(left))
	}
}

func TestCurateGroup_BatchLimitLeavesRestForNextSweep(t *testing.T) {
	msgs := numberedMsgs(402, 0)
	cfg, pending, sched := batchFixture(t, msgs, 100, 2)
	newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

	if len(sched.captured) != 2 {
		t.Fatalf("runs = %d, want 2", len(sched.captured))
	}
	if left := remaining(pending); len(left) != 202 || left[0].ID != msgs[200].ID {
		t.Fatalf("pending = %d, want the 202 not yet sent", len(left))
	}
}

func TestCurateGroup_BatchFailureStops(t *testing.T) {
	for name, second := range map[string]scheduler.RunOutcome{
		"run error":  {Err: errors.New("boom")},
		"loop kill":  {Result: &agent.RunResult{LoopKilled: true}},
		"early stop": {Result: &agent.RunResult{StopReason: "context budget"}},
	} {
		t.Run(name, func(t *testing.T) {
			msgs := numberedMsgs(402, 0)
			cfg, pending, sched := batchFixture(t, msgs, 100, 5)
			sched.outcomes = []scheduler.RunOutcome{sched.outcome, second}
			newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

			if len(sched.captured) != 2 {
				t.Fatalf("runs = %d, want to stop after the failed second batch", len(sched.captured))
			}
			if left := remaining(pending); len(left) != 302 || left[0].ID != msgs[100].ID {
				t.Fatalf("pending = %d, want only the first batch trimmed", len(left))
			}
		})
	}
}

// The write check is per batch: what an earlier batch wrote vouches for nothing
// in a later one.
func TestCurateGroup_BatchWithoutWriteStops(t *testing.T) {
	msgs := numberedMsgs(402, 0)
	cfg, pending, sched := batchFixture(t, msgs, 100, 5)
	sched.outcome = scheduler.RunOutcome{Result: &agent.RunResult{Content: "Nothing new to add."}}
	write := sched.onSchedule
	sched.onSchedule = func() {
		if len(sched.captured) == 1 {
			write()
		}
	}
	newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

	if len(sched.captured) != 2 {
		t.Fatalf("runs = %d, want to stop after the second batch", len(sched.captured))
	}
	if left := remaining(pending); len(left) != 302 || left[0].ID != msgs[100].ID {
		t.Fatalf("pending = %d, want only the first batch trimmed", len(left))
	}
}

// The agent loop cuts a message longer than gateway.max_message_chars bytes, so
// a batch must fit: nothing may be trimmed that was never sent.
func TestCurateGroup_BatchFitsMessageLimit(t *testing.T) {
	msgs := numberedMsgs(120, 150)
	cfg, pending, sched := batchFixture(t, msgs, 100, 50)
	cfg.Gateway.MaxMessageChars = 2000
	newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

	var sent strings.Builder
	for _, req := range sched.captured {
		if len(req.Message) > 2000 {
			t.Fatalf("message of %d bytes would be truncated", len(req.Message))
		}
		sent.WriteString(req.Message)
	}
	if len(remaining(pending)) != 40 {
		t.Fatalf("pending = %d, want 40", len(remaining(pending)))
	}
	for i := range 80 {
		if !strings.Contains(sent.String(), fmt.Sprintf("<m%03d>", i)) {
			t.Fatalf("message %d was trimmed without being sent", i)
		}
	}
}

// Without a configured limit the loop's own default (32000 bytes) applies.
func TestCurateGroup_BatchFitsDefaultLimit(t *testing.T) {
	cfg, pending, sched := batchFixture(t, numberedMsgs(402, 600), 1000, 100)
	newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

	if len(sched.captured) < 2 {
		t.Fatalf("runs = %d, want the messages split", len(sched.captured))
	}
	for _, req := range sched.captured {
		if len(req.Message) > config.DefaultMaxMessageChars {
			t.Fatalf("message of %d bytes would be truncated", len(req.Message))
		}
	}
}

func TestCurateGroup_BatchReadsUpdatedLongterm(t *testing.T) {
	cfg, pending, sched := batchFixture(t, numberedMsgs(60, 0), 30, 5)
	newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

	if len(sched.captured) != 2 || !strings.Contains(sched.captured[1].Message, "curated") {
		t.Fatalf("second batch must merge into what the first wrote; runs = %d", len(sched.captured))
	}
}

func TestCurateGroup_OversizeMessageIsCutNotStuck(t *testing.T) {
	msgs := numberedMsgs(2, 0)
	msgs[0].Body = "<m000>" + strings.Repeat("長", 2000)
	cfg, pending, sched := batchFixture(t, msgs, 100, 5)
	cfg.Gateway.MaxMessageChars = 2000
	newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

	if got := sentIn(sched, 2); fmt.Sprint(got) != "[0-0(1) 1-1(1)]" {
		t.Fatalf("batches = %v", got)
	}
	if first := sched.captured[0].Message; len(first) > 2000 || !strings.Contains(first, "[cut]") {
		t.Fatalf("oversize message not cut to the limit: %d bytes", len(first))
	}
}

// With no room for any message the run would be pointless and trimming unsafe.
func TestCurateGroup_NoRoomForMessagesKeepsPending(t *testing.T) {
	cfg, pending, sched := batchFixture(t, numberedMsgs(50, 0), 100, 5)
	cfg.Gateway.MaxMessageChars = 2000
	dir := filepath.Join(cfg.Agents.Defaults.Memory.VaultDir, "lineworks", "group-g1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "LONGTERM.md"), []byte(strings.Repeat("y", 5000)), 0o644); err != nil {
		t.Fatal(err)
	}
	newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

	if len(sched.captured) != 0 || len(remaining(pending)) != 50 {
		t.Fatalf("runs = %d, pending = %d; want no run and nothing trimmed", len(sched.captured), len(remaining(pending)))
	}
}

func TestCurationBatchSettings(t *testing.T) {
	var unset *config.GroupMemoryCurationConfig
	if unset.EffectiveBatchSize() != 100 || unset.EffectiveMaxBatches() != 5 {
		t.Fatalf("defaults = %d, %d; want 100, 5", unset.EffectiveBatchSize(), unset.EffectiveMaxBatches())
	}
	cfg := &config.Config{}
	cfg.ApplySystemConfigs(map[string]string{"curation.batch_size": "25"})
	cfg.ApplySystemConfigs(map[string]string{"curation.max_batches": "2"})
	if gc := cfg.Channels.GroupCuration; gc.EffectiveBatchSize() != 25 || gc.EffectiveMaxBatches() != 2 {
		t.Fatalf("system configs not applied: %+v", gc)
	}
}
