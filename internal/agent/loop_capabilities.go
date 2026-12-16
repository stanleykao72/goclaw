package agent

import (
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// MessageByteLimit is the length above which a turn truncates its message. The
// loop keeps the value it was built with; a config reload does not reach it.
func (l *Loop) MessageByteLimit() int {
	if l.maxMessageChars <= 0 {
		return config.DefaultMaxMessageChars
	}
	return l.maxMessageChars
}

// The methods here let a background job ask an agent's loop what a turn could
// do before paying for one. They read the same state a turn runs with.

// OffersTool reports whether a run shaped like req is offered the tool name,
// applying the same filtering as a turn.
func (l *Loop) OffersTool(req *RunRequest, name string) bool {
	defs, _, _ := l.buildFilteredTools(req, false, 0, l.maxIterations, nil, nil)
	for _, td := range defs {
		if td.Function != nil && td.Function.Name == name {
			return true
		}
	}
	return false
}

// WritesVaultMemory reports whether the memory files this agent writes go to
// the vault.
func (l *Loop) WritesVaultMemory() bool {
	return l.memoryBackend == "vault" && l.memoryMode != store.MemoryModeNotebook && l.memoryVaultDir != ""
}
