package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// twoCurators builds two agents with one LINE WORKS instance each; the instance
// of "first" comes first by name. Each instance has pending rows of its own group.
func twoCurators() (*fakeAgentResolver, *fakeChannelResolver, *fakePendingStore) {
	first := &store.AgentData{BaseModel: store.BaseModel{ID: uuid.New()}, AgentKey: "first", TenantID: store.MasterTenantID}
	second := &store.AgentData{BaseModel: store.BaseModel{ID: uuid.New()}, AgentKey: "second", TenantID: store.MasterTenantID}
	agents := &fakeAgentResolver{agent: first, byID: map[uuid.UUID]*store.AgentData{first.ID: first, second.ID: second}}
	channels := &fakeChannelResolver{instances: []store.ChannelInstanceData{
		{Name: "lineworks-a", ChannelType: "lineworks", AgentID: first.ID},
		{Name: "lineworks-b", ChannelType: "lineworks", AgentID: second.ID},
	}}
	pending := &fakePendingStore{byKey: map[string][]store.PendingMessage{}}
	for channel, group := range map[string]string{"lineworks-a": "ga", "lineworks-b": "gb"} {
		pending.groups = append(pending.groups, store.PendingMessageGroup{ChannelName: channel, HistoryKey: group, MessageCount: 5})
		pending.byKey[keyOf(channel, group)] = mkMsgs(group, 5)
	}
	return agents, channels, pending
}

func sweepWith(cfg *config.Config, agents curationAgentResolver, channels curationChannelResolver, pending store.PendingMessageStore) *fakeScheduler {
	sched := &fakeScheduler{outcome: scheduler.RunOutcome{Result: &agent.RunResult{}}}
	newCurationSweeper(cfg, pending, sched, agents, channels, &fakeSessionResetter{}, nil,
		testLoops(cfg, fixedAgents(agents), nil)).sweep(context.Background())
	return sched
}

func TestSweep_ConfiguredAgentBeatsInstanceOrder(t *testing.T) {
	agents, channels, pending := twoCurators()
	cfg := newTestCfg()
	cfg.Channels.GroupCuration.Agent = "second"

	sched := sweepWith(cfg, agents, channels, pending)

	if len(sched.captured) != 1 || !strings.Contains(sched.captured[0].SessionKey, "second") || sched.captured[0].ChatID != "gb" {
		t.Fatalf("expected the configured agent to curate its own group, got %+v", sched.captured)
	}
}

// A configured agent that does not exist must not be replaced by a guess.
func TestSweep_UnknownConfiguredAgentCuratesNothing(t *testing.T) {
	agents, channels, pending := twoCurators()
	cfg := newTestCfg()
	cfg.Channels.GroupCuration.Agent = "missing"

	sched := sweepWith(cfg, agents, channels, pending)

	if len(sched.captured) != 0 || len(pending.deleted) != 0 {
		t.Fatalf("expected no run and no trim, got %d runs, %d deletes", len(sched.captured), len(pending.deleted))
	}
}

// An instance of another channel type that happens to be named like the channel
// type does not decide who curates.
func TestSweep_InstanceNamedLikeTheTypeMustBeLineworks(t *testing.T) {
	agents, channels, pending := twoCurators()
	var other uuid.UUID
	for id, a := range agents.byID {
		if a.AgentKey == "second" {
			other = id
		}
	}
	channels.instances = append([]store.ChannelInstanceData{{Name: "lineworks", ChannelType: "line", AgentID: other}},
		channels.instances[0])

	sched := sweepWith(newTestCfg(), agents, channels, pending)

	if len(sched.captured) != 1 || !strings.Contains(sched.captured[0].SessionKey, "first") {
		t.Fatalf("expected the LINE WORKS instance's agent to curate, got %+v", sched.captured)
	}
}

func TestApplySystemConfigs_CurationAgentAlone(t *testing.T) {
	cfg := &config.Config{}

	cfg.ApplySystemConfigs(map[string]string{"curation.agent": "second"})

	if gc := cfg.Channels.GroupCuration; gc == nil || gc.Agent != "second" {
		t.Fatalf("curation.agent was not applied: %+v", gc)
	}
}
