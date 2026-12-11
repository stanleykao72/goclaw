package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// Fix round item 1: the vault-write ACL exemption exists only because the write
// is intercepted into the vault. A delegation artifact run skips every virtual-FS
// interceptor (including memIntc), so the write would fall through to the host
// filesystem; the exemption must not apply there.

func vaultGroupArtifactCtx(t *testing.T, artifact bool) (context.Context, string) {
	t.Helper()
	ws := t.TempDir()
	ctx := vaultTestCtx("vault", "lineworks", "group", "C1", "group:lineworks:C1")
	ctx = store.WithTenantID(ctx, uuid.New())
	ctx = WithToolWorkspace(ctx, ws)
	if artifact {
		ctx = WithDelegationID(ctx, "deleg-1")
		ctx = WithDelegationArtifactInputs(ctx, t.TempDir())
	}
	return ctx, ws
}

func TestWriteFile_VaultACLExemption_NotAppliedInDelegationArtifactRun(t *testing.T) {
	ctx, ws := vaultGroupArtifactCtx(t, true)
	tool := NewWriteFileTool(ws, false)
	tool.SetMemoryInterceptor(NewMemoryInterceptor(newMockMemoryStore(), ws, t.TempDir()))
	tool.SetConfigPermStore(stubConfigPermissionStore{allow: false})

	res := tool.Execute(ctx, map[string]any{"path": "MEMORY.md", "content": "x"})
	if !res.IsError || !strings.Contains(res.ForLLM, "permission denied") {
		t.Fatalf("artifact run must still hit the file-writer permission check, got IsError=%v %q", res.IsError, res.ForLLM)
	}
}

func TestEditFile_VaultACLExemption_NotAppliedInDelegationArtifactRun(t *testing.T) {
	ctx, ws := vaultGroupArtifactCtx(t, true)
	tool := NewEditTool(ws, false)
	tool.SetMemoryInterceptor(NewMemoryInterceptor(newMockMemoryStore(), ws, t.TempDir()))
	tool.SetConfigPermStore(stubConfigPermissionStore{allow: false})

	res := tool.Execute(ctx, map[string]any{"path": "MEMORY.md", "old_string": "a", "new_string": "b"})
	if !res.IsError || !strings.Contains(res.ForLLM, "permission denied") {
		t.Fatalf("artifact run must still hit the file-writer permission check, got IsError=%v %q", res.IsError, res.ForLLM)
	}
}

// Control: a normal (non-artifact) vault group write keeps the exemption, so the
// permission-denied answer above is attributable to the artifact-run condition.
func TestWriteFile_VaultACLExemption_StillAppliesOutsideArtifactRun(t *testing.T) {
	ctx, ws := vaultGroupArtifactCtx(t, false)
	tool := NewWriteFileTool(ws, false)
	tool.SetMemoryInterceptor(NewMemoryInterceptor(newMockMemoryStore(), ws, t.TempDir()))
	tool.SetConfigPermStore(stubConfigPermissionStore{allow: false})

	res := tool.Execute(ctx, map[string]any{"path": "MEMORY.md", "content": "x"})
	if res.IsError && strings.Contains(res.ForLLM, "permission denied") {
		t.Fatalf("vault-routed group memory write must stay exempt from the file-writer check, got %q", res.ForLLM)
	}
}
