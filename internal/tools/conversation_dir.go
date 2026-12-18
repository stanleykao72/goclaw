package tools

import (
	"context"
	"path/filepath"

	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// ConversationDir returns the directory that belongs to the asking conversation
// alone, the only place a channel may take an outbound file from. It is "" when
// there is no such directory: scheduled and system runs, or a workspace shared
// with other users or chats.
func ConversationDir(ctx context.Context) string {
	if !MessageTargetEnforced(ToolSessionKeyFromCtx(ctx)) {
		return ""
	}
	ws, user := ToolWorkspaceFromCtx(ctx), store.UserIDFromContext(ctx)
	if ws == "" || user == "" || filepath.Base(ws) != SanitizePathSegment(user) {
		return ""
	}
	return ws
}
