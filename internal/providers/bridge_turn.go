package providers

import "sync"

// BridgeTurn holds whom the running turn of a kept-alive CLI process acts for.
// One process serves everyone in a group, so its bridge must not keep the
// identity it was started for. Turns of one process run one at a time.
type BridgeTurn struct {
	mu      sync.Mutex
	bc      BridgeContext
	running bool
}

func (t *BridgeTurn) Set(bc BridgeContext) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.bc, t.running = bc, true
}

func (t *BridgeTurn) Clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.bc, t.running = BridgeContext{}, false
}

// Get returns the identity of the running turn; false between turns.
func (t *BridgeTurn) Get() (BridgeContext, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.bc, t.running
}
