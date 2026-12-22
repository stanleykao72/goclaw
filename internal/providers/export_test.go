package providers

import (
	"context"
	"time"

	"github.com/nextlevelbuilder/goclaw/internal/providers/agycli"
)

// For tests in package providers_test, which can import the gateway.
type AgySessionForTest = agySession

func WithAgySessionFactoryForTest(f func(context.Context, agycli.SessionOptions) (AgySessionForTest, error)) AgyCLIOption {
	return withAgyCLISessionFactory(f)
}

func WithAgyBridgeConfigForTest(f func(map[string]any) (string, error)) AgyCLIOption {
	return withAgyCLIWriteBridgeConfig(f)
}

func (p *AgyCLIProvider) ReapAllForTest() { p.reapIdle(time.Now().Add(24 * time.Hour)) }
