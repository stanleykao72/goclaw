package cmd

import (
	"context"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// timedMsgs makes one message of group g1 per minute offset, body "<mNN>".
func timedMsgs(minutes ...int) []store.PendingMessage {
	base := time.Now().Add(-time.Hour)
	msgs := mkMsgs("g1", len(minutes))
	for i, m := range minutes {
		msgs[i].CreatedAt = base.Add(time.Duration(m) * time.Minute)
		msgs[i].Body = "<m" + string(rune('0'+m/10)) + string(rune('0'+m%10)) + ">"
	}
	return msgs
}

// mergeFixture is one group holding rows under the channel type and under the
// curating agent's instance.
func mergeFixture(t *testing.T, legacy, instance []store.PendingMessage) (*config.Config, *fakePendingStore, *fakeScheduler, *curationSweeper) {
	t.Helper()
	hub := &store.AgentData{BaseModel: store.BaseModel{ID: uuid.New()}, AgentKey: "hub", TenantID: store.MasterTenantID}
	cfg := newTestCfg() // MinPending = 2, KeepRecent = 3
	pending := &fakePendingStore{byKey: map[string][]store.PendingMessage{
		keyOf("lineworks", "g1"):   legacy,
		keyOf("lineworks-a", "g1"): instance,
	}}
	pending.groups = []store.PendingMessageGroup{
		{ChannelName: "lineworks-a", HistoryKey: "g1", MessageCount: len(instance)},
		{ChannelName: "lineworks", HistoryKey: "g1", MessageCount: len(legacy)},
	}
	sched := &fakeScheduler{outcome: scheduler.RunOutcome{Result: &agent.RunResult{}}}
	curatorWrites(t, cfg, sched, "g1")
	agents := &fakeAgentResolver{agent: hub, byID: map[uuid.UUID]*store.AgentData{hub.ID: hub}}
	s := newCurationSweeper(cfg, pending, sched, agents,
		&fakeChannelResolver{instances: []store.ChannelInstanceData{{Name: "lineworks-a", ChannelType: "lineworks", AgentID: hub.ID}}},
		&fakeSessionResetter{}, nil, testLoops(cfg, fixedAgents(agents), nil))
	return cfg, pending, sched, s
}

var curatedMark = regexp.MustCompile(`<m\d\d>`)

func TestSweep_MergesNamesOfOneGroupOldestFirst(t *testing.T) {
	_, pending, sched, s := mergeFixture(t, timedMsgs(0, 2, 4), timedMsgs(1, 3, 5, 6, 7))

	s.sweep(context.Background())

	if len(sched.captured) != 1 {
		t.Fatalf("expected one run for the group, got %d", len(sched.captured))
	}
	got := curatedMark.FindAllString(sched.captured[0].Message, -1)
	want := []string{"<m00>", "<m01>", "<m02>", "<m03>", "<m04>", "<m05>", "<m06>", "<m07>"}
	if !slices.Equal(got, want) {
		t.Errorf("messages sent in order %v, want %v", got, want)
	}
	// keep_recent = 3 applies to the merged series, so every legacy row goes.
	if n := len(pending.byKey[keyOf("lineworks", "g1")]); n != 0 {
		t.Errorf("legacy rows left = %d, want 0", n)
	}
	if n := len(pending.byKey[keyOf("lineworks-a", "g1")]); n != 3 {
		t.Errorf("instance rows left = %d, want 3", n)
	}
}

// min_pending is about the group, however its rows are named.
func TestSweep_MinPendingCountsTheWholeGroup(t *testing.T) {
	_, _, sched, s := mergeFixture(t, timedMsgs(0), timedMsgs(1))

	s.sweep(context.Background())

	if len(sched.captured) != 1 {
		t.Fatalf("expected 1 run for two pending messages under two names, got %d", len(sched.captured))
	}
}
