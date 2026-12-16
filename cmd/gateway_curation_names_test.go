package cmd

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// An instance can be named like the channel type. Its rows belong to its agent,
// so they are curated only when that is the curating LINE WORKS instance.
func TestSweep_TypeNamedInstanceOfAnotherOwnerIsLeftAlone(t *testing.T) {
	cases := []struct {
		name        string
		channelType string
		owner       string
		listErr     error
		wantRuns    int
	}{
		{name: "another agent's instance", channelType: "lineworks", owner: "second"},
		{name: "another channel type", channelType: "line", owner: "second"},
		{name: "the curator's instance of another type", channelType: "line", owner: "first"},
		{name: "instances cannot be listed", channelType: "lineworks", owner: "second", listErr: errors.New("down")},
		{name: "the curator's own instance", channelType: "lineworks", owner: "first", wantRuns: 1},
		{name: "no such instance", wantRuns: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agents, channels, pending := twoCurators()
			channels.err = tc.listErr
			if tc.channelType != "" {
				var owner uuid.UUID
				for id, a := range agents.byID {
					if a.AgentKey == tc.owner {
						owner = id
					}
				}
				channels.instances = append(channels.instances,
					store.ChannelInstanceData{Name: "lineworks", ChannelType: tc.channelType, AgentID: owner})
			}
			// Only the type-named channel has rows.
			pending.groups = []store.PendingMessageGroup{{ChannelName: "lineworks", HistoryKey: "gx", MessageCount: 5}}
			pending.byKey = map[string][]store.PendingMessage{keyOf("lineworks", "gx"): mkMsgs("gx", 5)}
			cfg := newTestCfg()
			cfg.Channels.GroupCuration.Agent = "first"

			sched := sweepWith(cfg, agents, channels, pending)

			if len(sched.captured) != tc.wantRuns {
				t.Errorf("runs = %d, want %d", len(sched.captured), tc.wantRuns)
			}
			if tc.wantRuns == 0 && len(pending.deleted) != 0 {
				t.Errorf("rows were trimmed: %d delete calls", len(pending.deleted))
			}
		})
	}
}
