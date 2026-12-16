package cmd

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

type namedProvider struct{ providers.Provider }

func (namedProvider) Name() string { return "test-provider" }

// testLoops builds a real agent loop for the curating agent, so the tests run
// the tool filtering a turn runs. The agent writes memory to the vault unless
// its other_config says otherwise.
func testLoops(cfg *config.Config, agents func() curationAgentResolver, disabled map[string]bool) curationLoopResolver {
	return func(ctx context.Context, agentKey string) (curationLoop, error) {
		data, err := agents().GetByKey(ctx, agentKey)
		if err != nil {
			return nil, err
		}
		backend, mode := "vault", ""
		if len(data.OtherConfig) > 0 {
			backend, mode = data.ParseMemoryBackend(), data.ParseMemoryMode()
		}
		reg := tools.NewRegistry()
		reg.Register(tools.NewWriteFileTool("", true))
		return agent.NewLoop(agent.LoopConfig{
			ID:              data.AgentKey,
			Provider:        namedProvider{},
			Tools:           reg,
			ToolPolicy:      tools.NewPolicyEngine(&cfg.Tools),
			AgentToolPolicy: data.ParseToolsConfig(),
			DisabledTools:   disabled,
			MemoryBackend:   backend,
			MemoryMode:      mode,
			MemoryVaultDir:  "set",
			MaxMessageChars: cfg.Gateway.MaxMessageChars,
		}), nil
	}
}

// A hot-reloaded limit reaches the sweeper but not the loop, which keeps the
// one it was built with: a batch must fit what the loop will not truncate.
func TestCurateGroup_BatchFitsTheLoopsLimitAfterARaise(t *testing.T) {
	for name, tc := range map[string]struct{ loopLimit, want int }{
		"configured at start": {loopLimit: 2000, want: 2000},
		"default at start":    {loopLimit: 0, want: config.DefaultMaxMessageChars},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, pending, sched := batchFixture(t, numberedMsgs(60, 1000), 100, 5)
			atStart := &config.Config{}
			atStart.Gateway.MaxMessageChars = tc.loopLimit
			cfg.Gateway.MaxMessageChars = 1_000_000
			s := newTestSweeper(cfg, pending, sched)
			s.loops = testLoops(atStart, func() curationAgentResolver { return s.agents }, nil)

			s.curateGroup(context.Background(), "lineworks", "g1")

			if len(sched.captured) == 0 {
				t.Fatal("expected at least one run")
			}
			for i, req := range sched.captured {
				if len(req.Message) > tc.want {
					t.Errorf("batch %d is %d bytes, loop truncates above %d", i, len(req.Message), tc.want)
				}
			}
		})
	}
}

func fixedAgents(agents curationAgentResolver) func() curationAgentResolver {
	return func() curationAgentResolver { return agents }
}

// A turn that could not record anything is not paid for.
func TestSweep_SkipsGroupWhenNothingCouldBeWritten(t *testing.T) {
	cases := []struct {
		name       string
		tools      string
		memory     string
		globalDeny []string
		disabled   map[string]bool
		noVault    bool
		noLoop     bool
		wantReason string
	}{
		{name: "no vault configured", noVault: true, wantReason: "no memory vault configured"},
		{name: "agent cannot be loaded", noLoop: true, wantReason: "cannot load the curating agent"},
		{name: "database memory backend", memory: `{"memory_backend":"db"}`, wantReason: "does not write memory to the vault"},
		{name: "notebook-only memory", memory: `{"memory_backend":"vault","memory_mode":"notebook"}`, wantReason: "does not write memory to the vault"},
		{name: "agent denies write_file", tools: `{"deny":["write_file"]}`, wantReason: "write_file not available"},
		{name: "global deny of write_file", globalDeny: []string{"write_file"}, wantReason: "write_file not available"},
		{name: "write_file disabled for the tenant", disabled: map[string]bool{"write_file": true}, wantReason: "write_file not available"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prev)

			cfg := newTestCfg()
			cfg.Tools.Deny = tc.globalDeny
			if tc.noVault {
				cfg.Agents.Defaults.Memory = nil
			}
			agents := &fakeAgentResolver{agent: &store.AgentData{
				AgentKey: "hub", TenantID: store.MasterTenantID,
				ToolsConfig: []byte(tc.tools), OtherConfig: []byte(tc.memory),
			}}
			pending := &fakePendingStore{
				groups: []store.PendingMessageGroup{{ChannelName: "lineworks", HistoryKey: "g1", MessageCount: 10}},
				byKey:  map[string][]store.PendingMessage{keyOf("lineworks", "g1"): mkMsgs("g1", 10)},
			}
			sched := &fakeScheduler{outcome: scheduler.RunOutcome{Result: &agent.RunResult{Content: curationNoUpdateReply}}}
			loops := testLoops(cfg, fixedAgents(agents), tc.disabled)
			if tc.noLoop {
				loops = func(context.Context, string) (curationLoop, error) { return nil, errors.New("boom") }
			}
			s := newCurationSweeper(cfg, pending, sched, agents, &fakeChannelResolver{}, &fakeSessionResetter{}, nil, loops)

			s.sweep(context.Background())

			if len(sched.captured) != 0 || len(pending.deleted) != 0 {
				t.Fatalf("expected no run and no trim, got %d runs, %d deletes", len(sched.captured), len(pending.deleted))
			}
			out := logs.String()
			if n := strings.Count(out, "group curation: not curating"); n != 1 || !strings.Contains(out, tc.wantReason) {
				t.Errorf("want one warn with reason %q, got %d:\n%s", tc.wantReason, n, out)
			}
		})
	}
}
