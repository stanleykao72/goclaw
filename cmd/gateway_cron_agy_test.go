package cmd

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// The recipient of a scheduled job is told why there is no answer.
func TestCronTellsTheUserWhenThereIsNoAnswer(t *testing.T) {
	for failure, want := range map[error]string{
		providers.ErrAgyNoAnswer: providers.AgyNoAnswerNotice,
		providers.ErrAgyBlocked:  providers.AgyBlockedNotice,
	} {
		sched := scheduler.NewScheduler(scheduler.DefaultLanes(),
			scheduler.QueueConfig{Mode: scheduler.QueueModeQueue, Cap: 1, MaxConcurrent: 1},
			func(context.Context, agent.RunRequest) (*agent.RunResult, error) {
				return nil, fmt.Errorf("llm call: %w", failure)
			})
		msgBus := bus.New()
		handler := makeCronJobHandler(sched, msgBus, &config.Config{}, nil, nil, nil, nil, nil, nil)
		_, err := handler(&store.CronJob{ID: "j1", Name: "n", AgentID: "a", UserID: "u", Deliver: true, DeliverChannel: "telegram", DeliverTo: "chat-1"})
		if !errors.Is(err, failure) {
			t.Errorf("err=%v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if msg, ok := msgBus.SubscribeOutbound(ctx); !ok || msg.Content != want || msg.ChatID != "chat-1" {
			t.Errorf("ok=%v message=%+v, want %q", ok, msg, want)
		}
		cancel()
		msgBus.Close()
		sched.Stop()
	}
}
