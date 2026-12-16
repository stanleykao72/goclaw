package cmd

import (
	"context"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// notALoop is an agent curation cannot inspect.
type notALoop struct{ agent.Agent }

func (notALoop) ID() string { return "other" }

// The gateway wires curation to the router the scheduler runs turns with.
func TestRouterCurationLoops(t *testing.T) {
	router := agent.NewRouter()
	router.SetResolver(func(_ context.Context, key string) (agent.Agent, error) {
		if key == "other" {
			return notALoop{}, nil
		}
		reg := tools.NewRegistry()
		reg.Register(tools.NewWriteFileTool("", true))
		return agent.NewLoop(agent.LoopConfig{
			ID: key, Provider: namedProvider{}, Tools: reg,
			MemoryBackend: "vault", MemoryVaultDir: "set", MaxMessageChars: 1234,
		}), nil
	})
	loops := routerCurationLoops(router)

	loop, err := loops(context.Background(), "hub")
	if err != nil {
		t.Fatal(err)
	}
	if !loop.WritesVaultMemory() || loop.MessageByteLimit() != 1234 ||
		!loop.OffersTool(&agent.RunRequest{}, "write_file") || loop.OffersTool(&agent.RunRequest{}, "exec") {
		t.Error("the loop does not answer from its own configuration")
	}
	if _, err := loops(context.Background(), "other"); err == nil {
		t.Error("an agent that is not a loop must be an error")
	}
}

// The vault setting can be reloaded during a turn: without a vault there is
// nothing to verify against, so the batch and the later ones keep their messages.
func TestCurateGroup_VaultRemovedDuringTurnKeepsPending(t *testing.T) {
	cfg, pending, sched := batchFixture(t, numberedMsgs(12, 0), 5, 5)
	cfg.Channels.GroupCuration.KeepRecent = 1
	sched.outcome = scheduler.RunOutcome{Result: &agent.RunResult{Content: curationNoUpdateReply}}
	sched.onSchedule = func() {
		if len(sched.captured) == 1 {
			cfg.Agents.Defaults.Memory = nil
		}
	}

	newTestSweeper(cfg, pending, sched).curateGroup(context.Background(), "lineworks", "g1")

	if len(sched.captured) != 1 || len(pending.deleted) != 0 || len(remaining(pending)) != 12 {
		t.Fatalf("expected one run and nothing trimmed, got %d runs, %d delete calls, %d pending",
			len(sched.captured), len(pending.deleted), len(remaining(pending)))
	}
}
