package cmd

import (
	"context"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
)

// The loop can be rebuilt while a group is being curated (cache expiry or
// invalidation). A no-update reply counts only while write_file is available.
func TestCurateGroup_WriteFileRemovedMidGroupKeepsPending(t *testing.T) {
	cases := []struct {
		name            string
		removed         func(runs, trims int) bool
		wantTrims, left int
	}{
		{name: "before the second batch", removed: func(_, trims int) bool { return trims > 0 }, wantTrims: 1, left: 7},
		{name: "once the turn is queued", removed: func(runs, _ int) bool { return runs > 0 }, wantTrims: 0, left: 12},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, pending, sched := batchFixture(t, numberedMsgs(12, 0), 5, 5)
			cfg.Channels.GroupCuration.KeepRecent = 1
			sched.onSchedule = nil // nothing is written
			sched.outcome = scheduler.RunOutcome{Result: &agent.RunResult{Content: curationNoUpdateReply}}
			s := newTestSweeper(cfg, pending, sched)
			agents := func() curationAgentResolver { return s.agents }
			s.loops = func(ctx context.Context, key string) (curationLoop, error) {
				var disabled map[string]bool
				if tc.removed(len(sched.captured), len(pending.deleted)) {
					disabled = map[string]bool{"write_file": true}
				}
				return testLoops(cfg, agents, disabled)(ctx, key)
			}

			s.curateGroup(context.Background(), "lineworks", "g1")

			if len(sched.captured) != 1 {
				t.Errorf("runs = %d, want 1", len(sched.captured))
			}
			if len(pending.deleted) != tc.wantTrims || len(remaining(pending)) != tc.left {
				t.Errorf("trims = %d, pending = %d; want %d and %d",
					len(pending.deleted), len(remaining(pending)), tc.wantTrims, tc.left)
			}
		})
	}
}
