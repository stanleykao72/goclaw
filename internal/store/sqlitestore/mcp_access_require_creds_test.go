//go:build sqlite || sqliteonly

package sqlitestore

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// Fix round item 2 (sqlite twin of the PG integration test): ListAccessible
// must read the require_user_credentials column.
func TestSQLiteMCPListAccessible_ReadsRequireUserCredentialsColumn(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := EnsureSchema(db); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	tenantID, agentID := seedSQLiteTenantAgent(t, db)
	ctx := store.WithTenantID(context.Background(), tenantID)
	s := NewSQLiteMCPServerStore(db, "")

	srv := &store.MCPServerData{
		Name:                   "col-flag-" + uuid.NewString()[:8],
		Transport:              "stdio",
		Command:                "true",
		Enabled:                true,
		RequireUserCredentials: true,
		CreatedBy:              "test-user",
	}
	if err := s.CreateServer(ctx, srv); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	if err := s.GrantToAgent(ctx, &store.MCPAgentGrant{ServerID: srv.ID, AgentID: agentID, Enabled: true, GrantedBy: "test-user"}); err != nil {
		t.Fatalf("GrantToAgent: %v", err)
	}

	for _, user := range []string{"real-user", "", "system"} {
		accessible, err := s.ListAccessible(ctx, agentID, user)
		if err != nil {
			t.Fatalf("ListAccessible(%q): %v", user, err)
		}
		var found, flag bool
		for _, a := range accessible {
			if a.Server.ID == srv.ID {
				found, flag = true, a.Server.RequireUserCredentials
			}
		}
		if !found {
			t.Fatalf("ListAccessible(%q) did not return the granted server", user)
		}
		if !flag {
			t.Fatalf("ListAccessible(%q): RequireUserCredentials read back false, column value is true", user)
		}
	}
}
