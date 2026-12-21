package heartbeat

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/agent"
	"github.com/nextlevelbuilder/goclaw/internal/providers"
	"github.com/nextlevelbuilder/goclaw/internal/scheduler"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

type oneAgent struct{ store.AgentStore }

func (oneAgent) GetByIDUnscoped(context.Context, uuid.UUID) (*store.AgentData, error) {
	return &store.AgentData{AgentKey: "a"}, nil
}
func (oneAgent) GetAgentContextFiles(context.Context, uuid.UUID) ([]store.AgentContextFileData, error) {
	return []store.AgentContextFileData{{FileName: "HEARTBEAT.md", Content: "check"}}, nil
}

type quietStore struct{ store.HeartbeatStore }

func (quietStore) InsertLog(context.Context, *store.HeartbeatRunLog) error            { return nil }
func (quietStore) UpdateState(context.Context, uuid.UUID, store.HeartbeatState) error { return nil }

func TestHeartbeatDoesNotRepeatATurnWithNoAnswer(t *testing.T) {
	t.Run("no answer", func(t *testing.T) { heartbeatNotice(t, providers.ErrAgyNoAnswer, providers.AgyNoAnswerNotice) })
	t.Run("blocked", func(t *testing.T) { heartbeatNotice(t, providers.ErrAgyBlocked, providers.AgyBlockedNotice) })
}

func heartbeatNotice(t *testing.T, failure error, want string) {
	runs := 0
	events := &mockEventPublisher{}
	ticker := NewTicker(TickerConfig{Store: quietStore{}, Agents: oneAgent{}, MsgBus: events,
		RunAgent: func(context.Context, agent.RunRequest) <-chan scheduler.RunOutcome {
			runs++
			ch := make(chan scheduler.RunOutcome, 1)
			ch <- scheduler.RunOutcome{Err: fmt.Errorf("llm call: %w", failure)}
			return ch
		}})
	channel, chat := "lineworks", "chat-1"
	ticker.runOne(context.Background(), store.AgentHeartbeat{MaxRetries: 2, Channel: &channel, ChatID: &chat})
	if runs != 1 {
		t.Errorf("runs=%d", runs)
	}
	if len(events.messages) != 1 || events.messages[0].Content != want {
		t.Errorf("messages=%v", events.messages)
	}
}
