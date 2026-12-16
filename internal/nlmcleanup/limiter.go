package nlmcleanup

import (
	"context"
	"sync"
	"time"
)

// defaultRPS is the conservative Drive request rate when none is configured.
// The shared rclone GCP project enforces a per-minute query quota across all
// of its users, so the cleanup deliberately stays slow.
const defaultRPS = 3.0

// newLimiter returns a Wait func that spaces calls 1/rps apart and honours ctx.
func newLimiter(rps float64) func(context.Context) error {
	if rps <= 0 {
		rps = defaultRPS
	}
	gap := time.Duration(float64(time.Second) / rps)
	var mu sync.Mutex
	var next time.Time
	return func(ctx context.Context) error {
		mu.Lock()
		now := time.Now()
		if next.Before(now) {
			next = now
		}
		wait := next.Sub(now)
		next = next.Add(gap)
		mu.Unlock()
		if wait <= 0 {
			return ctx.Err()
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
}
