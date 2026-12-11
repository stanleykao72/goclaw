package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/store"
)

// Spec: gateway-bridge-security > per-user MCP credential isolation (design D6).
// The bridge force-route path must honour the same OAuth rule as the native
// loop: an OAuth-active server authenticates ONLY with the user's OAuth token,
// so with no token available the server is skipped and the shared server-level
// credential is never used. The test points the server at a counting HTTP
// endpoint: any connection attempt is a violation.

func oauthBridgeServer(name, url string) store.MCPAccessInfo {
	return store.MCPAccessInfo{
		Server: store.MCPServerData{
			BaseModel: store.BaseModel{ID: uuid.New()},
			Name:      name,
			Enabled:   true,
			Transport: "streamable-http",
			URL:       url,
			APIKey:    "shared-server-key",
			Settings:  json.RawMessage(`{"oauth":{"auth_type":"oauth"}}`),
		},
	}
}

func countingEndpoint(t *testing.T) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(ts.Close)
	return ts, &hits
}

// No OAuth token source on the bridge: the OAuth server must be skipped before
// any connection (no shared-credential fallback).
func TestResolveExternalBridgeTools_OAuthServerWithoutTokenIsSkipped(t *testing.T) {
	ts, hits := countingEndpoint(t)
	srv := oauthBridgeServer("oauth-srv", ts.URL)
	st := newFakeBridgeStore([]store.MCPAccessInfo{srv})
	pool := NewPool(PoolConfig{})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, _, err := ResolveExternalBridgeTools(ctx, st, pool, nil,
		uuid.New(), uuid.New(), "user-1", "", "direct", "telegram")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("OAuth server without token must expose no tools, got %d", len(out))
	}
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Fatalf("OAuth server was contacted %d time(s) with the shared credential; must be skipped before connecting", n)
	}
}

// Static per-user credentials must not turn an OAuth server into an
// authenticated one on the bridge either (same bypass the native loop closes).
func TestResolveExternalBridgeTools_OAuthServerIgnoresStaticUserCreds(t *testing.T) {
	ts, hits := countingEndpoint(t)
	srv := oauthBridgeServer("oauth-srv", ts.URL)
	st := newFakeBridgeStore([]store.MCPAccessInfo{srv})
	st.creds[srv.Server.ID.String()+"|user-1"] = &store.MCPUserCredentials{APIKey: "user-static-key"}
	pool := NewPool(PoolConfig{})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, _, err := ResolveExternalBridgeTools(ctx, st, pool, nil,
		uuid.New(), uuid.New(), "user-1", "", "direct", "telegram")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out) != 0 || atomic.LoadInt32(hits) != 0 {
		t.Fatalf("static creds must not authenticate an OAuth server: tools=%d hits=%d", len(out), atomic.LoadInt32(hits))
	}
}

type countingOAuthProvider struct {
	token       string
	err         error
	tokenCalls  int32
	invalidated int32
}

func (f *countingOAuthProvider) GetValidToken(context.Context, uuid.UUID, uuid.UUID, string) (string, error) {
	atomic.AddInt32(&f.tokenCalls, 1)
	return f.token, f.err
}

func (f *countingOAuthProvider) InvalidateCache(uuid.UUID, string) {
	atomic.AddInt32(&f.invalidated, 1)
}

// Native and bridge share one helper: with no token the OAuth server is
// skipped before any connection, even if the server carries a shared api key
// and the user static creds.
func TestBuildUserCredServerToolsOAuth_NoTokenSkips(t *testing.T) {
	ts, hits := countingEndpoint(t)
	srv := oauthBridgeServer("oauth-srv", ts.URL)
	prov := &countingOAuthProvider{token: ""}
	st := newFakeBridgeStore([]store.MCPAccessInfo{srv})

	out := BuildUserCredServerToolsOAuth(context.Background(), st, NewPool(PoolConfig{}), nil, uuid.New(),
		srv, "user-1", &store.MCPUserCredentials{APIKey: "user-static-key"}, prov)
	if len(out) != 0 || atomic.LoadInt32(hits) != 0 {
		t.Fatalf("no token must skip the server: tools=%d hits=%d", len(out), atomic.LoadInt32(hits))
	}
	if atomic.LoadInt32(&prov.tokenCalls) != 1 {
		t.Fatalf("token provider consulted %d times, want 1", prov.tokenCalls)
	}
}

// A 401 from the OAuth server evicts the cached token and does NOT purge
// static credentials (there are none for an OAuth server).
func TestBuildUserCredServerToolsOAuth_401EvictsTokenCache(t *testing.T) {
	var gotAuth atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer ts.Close()
	srv := oauthBridgeServer("oauth-srv", ts.URL)
	prov := &countingOAuthProvider{token: "tok-1"}
	st := newFakeBridgeStore([]store.MCPAccessInfo{srv})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out := BuildUserCredServerToolsOAuth(ctx, st, NewPool(PoolConfig{}), nil, uuid.New(), srv, "user-1", nil, prov)
	if len(out) != 0 {
		t.Fatalf("rejected token must yield no tools, got %d", len(out))
	}
	if a, _ := gotAuth.Load().(string); a != "Bearer tok-1" {
		t.Fatalf("Authorization sent = %q, want the OAuth bearer (not the shared server key)", a)
	}
	if atomic.LoadInt32(&prov.invalidated) != 1 {
		t.Fatalf("401 must evict the OAuth token cache once, got %d", prov.invalidated)
	}
	if atomic.LoadInt32(&st.deleteCalls) != 0 {
		t.Fatal("OAuth server has no static creds to purge")
	}
}

// Task 3.8: upstream promoted require_user_credentials to a top-level column
// (migration 092); the bridge must honour the column even when the settings
// JSONB has no such key, otherwise the server is treated as shared and every
// user would connect with the server-level credential.
func TestResolveExternalBridgeTools_RequireUserCredsColumn_NoCreds_Skipped(t *testing.T) {
	ts, hits := countingEndpoint(t)
	srv := store.MCPAccessInfo{Server: store.MCPServerData{
		BaseModel:              store.BaseModel{ID: uuid.New()},
		Name:                   "column-flag-srv",
		Enabled:                true,
		Transport:              "streamable-http",
		URL:                    ts.URL,
		APIKey:                 "shared-server-key",
		RequireUserCredentials: true, // column only; Settings has no key
	}}
	st := newFakeBridgeStore([]store.MCPAccessInfo{srv})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, _, err := ResolveExternalBridgeTools(ctx, st, NewPool(PoolConfig{}), nil,
		uuid.New(), uuid.New(), "user-1", "", "direct", "telegram")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out) != 0 || atomic.LoadInt32(hits) != 0 {
		t.Fatalf("column-flagged per-user server without creds must be skipped before connecting: tools=%d hits=%d", len(out), atomic.LoadInt32(hits))
	}
}
