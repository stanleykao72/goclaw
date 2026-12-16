package nlmcleanup

import (
	"context"
	"testing"
	"time"
)

func TestLimiter_SpacesCallsByGap(t *testing.T) {
	wait := newLimiter(50) // 20ms gap
	start := time.Now()
	for i := 0; i < 4; i++ {
		if err := wait(context.Background()); err != nil {
			t.Fatalf("wait %d: %v", i, err)
		}
	}
	// First call is immediate; calls 2..4 each wait one more gap: >= 3*20ms.
	if got := time.Since(start); got < 55*time.Millisecond {
		t.Fatalf("4 calls took %v, want >= ~60ms (spacing not enforced)", got)
	}
}

func TestLimiter_ZeroOrNegativeRPSUsesDefault(t *testing.T) {
	for _, rps := range []float64{0, -5} {
		wait := newLimiter(rps)
		if err := wait(context.Background()); err != nil {
			t.Fatalf("rps=%v first call: %v", rps, err)
		}
		start := time.Now()
		if err := wait(context.Background()); err != nil {
			t.Fatalf("rps=%v second call: %v", rps, err)
		}
		// defaultRPS=3 → ~333ms gap; must not be unlimited and not hang.
		d := time.Since(start)
		if d < 250*time.Millisecond || d > 2*time.Second {
			t.Fatalf("rps=%v second call waited %v, want ~333ms (default %v rps)", rps, d, defaultRPS)
		}
	}
}

func TestLimiter_HonoursContextCancel(t *testing.T) {
	wait := newLimiter(0.5) // 2s gap
	_ = wait(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := wait(ctx); err == nil {
		t.Fatal("expected ctx error while waiting")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cancel not honoured promptly: %v", time.Since(start))
	}
}

func TestLimiter_AlreadyCancelledContextReturnsError(t *testing.T) {
	wait := newLimiter(1000)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := wait(ctx); err == nil {
		t.Fatal("cancelled ctx must return an error even when no wait is needed")
	}
}
