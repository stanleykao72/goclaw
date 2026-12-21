package cmd

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
)

// The leader's report turn may have no answer too; the user is told once.
func TestAnnounceTellsTheUserWhenThereIsNoAnswer(t *testing.T) {
	t.Run("no answer", func(t *testing.T) { announceNotice(t, providers.ErrAgyNoAnswer, providers.AgyNoAnswerNotice) })
	t.Run("blocked", func(t *testing.T) { announceNotice(t, providers.ErrAgyBlocked, providers.AgyBlockedNotice) })
}

func announceNotice(t *testing.T, failure error, want string) {
	sched := scheduler.NewScheduler(
		scheduler.DefaultLanes(),
		scheduler.QueueConfig{Mode: scheduler.QueueModeQueue, Cap: 1, MaxConcurrent: 1},
		func(context.Context, agent.RunRequest) (*agent.RunResult, error) {
			return nil, fmt.Errorf("llm call: %w", failure)
		},
	)
	defer sched.Stop()
	msgBus := bus.New()
	defer msgBus.Close()

	routing := announceRouting{LeadAgent: "lead", LeadSessionKey: "agent:lead:announce-agy", OrigChannel: "telegram", OrigChatID: "chat-1"}
	enqueueAnnounce(routing.LeadSessionKey, announceEntry{MemberAgent: "a", Content: "done"})
	processAnnounceLoop(context.Background(), routing, sched, msgBus, nil, nil, &config.Config{}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	msg, ok := msgBus.SubscribeOutbound(ctx)
	if !ok || msg.Content != want || msg.ChatID != "chat-1" {
		t.Errorf("ok=%v message=%+v", ok, msg)
	}
}
