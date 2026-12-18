package cmd

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/sessions"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

func round3Scheduler(run func(agent.RunRequest) *agent.RunResult) *scheduler.Scheduler {
	return scheduler.NewScheduler(
		scheduler.DefaultLanes(),
		scheduler.QueueConfig{Mode: scheduler.QueueModeQueue, Cap: 1, Drop: scheduler.DropOld, MaxConcurrent: 1},
		func(_ context.Context, req agent.RunRequest) (*agent.RunResult, error) { return run(req), nil },
	)
}

// A scheduled reply that names a file it cannot send carries the name along,
// so that the channel says so.
func TestCronOutputKeepsMentionedFiles(t *testing.T) {
	mb := bus.New()
	defer mb.Close()
	sched := round3Scheduler(func(agent.RunRequest) *agent.RunResult {
		return &agent.RunResult{Content: "日報", MentionedFiles: []string{"/w/a.pdf"}}
	})
	defer sched.Stop()
	handler := makeCronJobHandler(sched, mb, &config.Config{}, nil, nil, nil, nil, nil, nil)
	if _, err := handler(&store.CronJob{ID: uuid.NewString(), TenantID: uuid.New(), Name: "daily", AgentID: "reporter",
		UserID: "user-1", Stateless: true, Deliver: true, DeliverChannel: "telegram", DeliverTo: "chat-1",
		Payload: store.CronPayload{Kind: "agent_turn", Message: "report"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	msg, ok := mb.SubscribeOutbound(ctx)
	if !ok || len(msg.MentionedFiles) != 1 {
		t.Errorf("ok=%v message=%+v", ok, msg)
	}
}

type round3Agent struct{ agent.Agent }

// The router's cache key carries the tenant.
func (round3Agent) ID() string                   { return store.MasterTenantID.String() + ":worker" }
func (round3Agent) Model() string                { return "m" }
func (round3Agent) ProviderName() string         { return "p" }
func (round3Agent) UUID() uuid.UUID              { return uuid.Nil }
func (round3Agent) OtherConfig() json.RawMessage { return nil }
func (round3Agent) Provider() providers.Provider { return nil }

type round3Sessions struct{ store.SessionStore }

func (round3Sessions) SetSessionMetadata(context.Context, string, map[string]string) {}

// An inbound channel message reaches the agent marked as the user's own turn.
func TestInboundMessageIsAUserTurn(t *testing.T) {
	scheduled := make(chan agent.RunRequest, 4)
	sched := round3Scheduler(func(req agent.RunRequest) *agent.RunResult {
		select {
		case scheduled <- req:
		default:
		}
		return &agent.RunResult{Content: "ok"}
	})
	defer sched.Stop()
	router := agent.NewRouter()
	router.Register(round3Agent{})
	mb := bus.New()
	defer mb.Close()
	deps := &ConsumerDeps{Cfg: &config.Config{}, Agents: router, Sched: sched, ChannelMgr: channels.NewManager(mb), MsgBus: mb,
		SessStore: round3Sessions{}}
	defer deps.BgWg.Wait()
	processNormalMessage(context.Background(), bus.InboundMessage{Channel: "lw", SenderID: "user-1", ChatID: "user-1",
		Content: "hi", PeerKind: string(sessions.PeerDirect), AgentID: "worker"}, deps)
	select {
	case req := <-scheduled:
		if !req.UserTurn {
			t.Errorf("request not marked: sender=%q", req.SenderID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("never scheduled")
	}
}

func TestIsUserTurn(t *testing.T) {
	for _, c := range []struct {
		sender, runKind string
		want            bool
	}{
		{"lineworks:u1", "", true}, {"u1", "", true},
		{"", "", false}, {"system:escalation", "", false}, {"ticker:system", "", false},
		{"subagent:x", "", false}, {"teammate:x", "", false}, {"u1", "notification", false},
	} {
		msg := bus.InboundMessage{SenderID: c.sender, Metadata: map[string]string{"run_kind": c.runKind}}
		if got := isUserTurn(msg); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
