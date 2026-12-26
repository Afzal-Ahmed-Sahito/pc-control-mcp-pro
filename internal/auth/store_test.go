package auth

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStoreDiskPersistenceAndDPAPIRoundtrip(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "oauth_state.dat")
	store, err := NewStore(statePath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	now := time.Now().UTC()
	if err := store.ReconcileStaticClient(&Client{
		ClientID:                "static-1",
		ClientSecretHash:        hashSecret("static-sec"),
		ClientName:              "Static",
		TokenEndpointAuthMethod: "client_secret_post",
		CreatedAt:               now,
		Source:                  "static",
	}); err != nil {
		t.Fatalf("ReconcileStaticClient: %v", err)
	}
	if err := store.PutClient(&Client{
		ClientID:                "gpc_dyn",
		ClientName:              "Dynamic Client",
		RedirectURIs:            []string{"https://client.example/cb"},
		TokenEndpointAuthMethod: "none",
		CreatedAt:               now,
		Source:                  "dcr",
	}); err != nil {
		t.Fatalf("PutClient: %v", err)
	}

	activeAccess := &TokenRecord{
		TokenHash:  hashSecret("raw-access-1"),
		ClientID:   "gpc_dyn",
		ClientName: "Dynamic Client",
		Scopes:     []string{DefaultScope},
		Resource:   "https://server.example/mcp",
		IssuedAt:   now,
		ExpiresAt:  now.Add(15 * time.Minute),
	}
	expiredAccess := &TokenRecord{
		TokenHash:  hashSecret("raw-access-expired"),
		ClientID:   "gpc_dyn",
		ClientName: "Dynamic Client",
		Scopes:     []string{DefaultScope},
		IssuedAt:   now.Add(-time.Hour),
		ExpiresAt:  now.Add(-time.Minute),
	}
	activeRefresh := &TokenRecord{
		TokenHash:  hashSecret("raw-refresh-1"),
		ClientID:   "gpc_dyn",
		ClientName: "Dynamic Client",
		Scopes:     []string{DefaultScope},
		Resource:   "https://server.example/mcp",
		IssuedAt:   now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}
	if err := store.PutTokens(activeAccess, activeRefresh); err != nil {
		t.Fatalf("PutTokens: %v", err)
	}
	if err := store.PutTokens(expiredAccess, nil); err != nil {
		t.Fatalf("PutTokens expired: %v", err)
	}

	rawOnDisk, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ReadFile state: %v", err)
	}
	if runtime.GOOS == "windows" {
		if bytes.Contains(rawOnDisk, []byte("gpc_dyn")) || bytes.Contains(rawOnDisk, []byte("Dynamic Client")) {
			t.Fatal("expected Windows DPAPI-encrypted state on disk, found plaintext client ID")
		}
	}

	// Reload from disk: expired access token must be pruned, active items must survive.
	reloaded, err := NewStore(statePath)
	if err != nil {
		t.Fatalf("NewStore reload: %v", err)
	}
	c, a, r := reloaded.Stats()
	if c != 2 || a != 1 || r != 1 {
		t.Fatalf("reloaded Stats() = (%d,%d,%d), want (2,1,1)", c, a, r)
	}
	if _, ok := reloaded.GetAccessToken("raw-access-expired"); ok {
		t.Fatal("expired access token should have been pruned on reload")
	}
	if rec, cl, ok := reloaded.LookupAccessTokenWithClient("raw-access-1"); !ok || rec.ClientID != "gpc_dyn" || cl == nil || cl.ClientName != "Dynamic Client" {
		t.Fatalf("LookupAccessTokenWithClient failed after reload: ok=%v rec=%+v cl=%+v", ok, rec, cl)
	}

	// RevokeAll clears dynamic clients and all tokens, preserving static clients.
	if err := reloaded.RevokeAll(); err != nil {
		t.Fatalf("RevokeAll: %v", err)
	}
	reloaded2, err := NewStore(statePath)
	if err != nil {
		t.Fatalf("NewStore reload2: %v", err)
	}
	c, a, r = reloaded2.Stats()
	if c != 1 || a != 0 || r != 0 {
		t.Fatalf("post-RevokeAll Stats() = (%d,%d,%d), want (1,0,0)", c, a, r)
	}
	if _, ok := reloaded2.GetClient("static-1"); !ok {
		t.Fatal("RevokeAll should preserve static client")
	}
}

func TestStoreCorruptFileFails(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "corrupt.dat")
	if err := os.WriteFile(statePath, []byte("not valid encrypted or json state"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewStore(statePath)
	if err == nil {
		t.Fatal("expected error loading corrupt state file")
	}
	if !errors.Is(err, ErrCorruptState) {
		t.Fatalf("expected ErrCorruptState, got %v", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%q", statePath)) {
		t.Fatalf("expected error to include file path %q, got %v", statePath, err)
	}
}

func TestStoreSliceIsolation(t *testing.T) {
	store, _ := NewStore("")
	uris := []string{"https://client.example/cb"}
	if err := store.PutClient(&Client{
		ClientID:     "c1",
		RedirectURIs: uris,
		Source:       "dcr",
	}); err != nil {
		t.Fatal(err)
	}
	uris[0] = "https://mutated.example/cb"

	cl, ok := store.GetClient("c1")
	if !ok || cl.RedirectURIs[0] != "https://client.example/cb" {
		t.Fatalf("PutClient aliased caller RedirectURIs slice: %+v", cl)
	}
	cl.RedirectURIs[0] = "https://mutated-again.example/cb"
	cl2, _ := store.GetClient("c1")
	if cl2.RedirectURIs[0] != "https://client.example/cb" {
		t.Fatalf("GetClient aliased internal RedirectURIs slice: %+v", cl2)
	}

	scopes := []string{DefaultScope}
	if err := store.PutTokens(&TokenRecord{
		TokenHash: hashSecret("tok1"),
		ClientID:  "c1",
		Scopes:    scopes,
		IssuedAt:  time.Now().UTC(),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}, nil); err != nil {
		t.Fatal(err)
	}
	scopes[0] = "mutated"
	rec, _ := store.GetAccessToken("tok1")
	if rec.Scopes[0] != DefaultScope {
		t.Fatalf("PutTokens aliased caller Scopes slice: %+v", rec)
	}
	rec.Scopes[0] = "mutated-2"
	rec2, _, ok := store.LookupAccessTokenWithClient("tok1")
	if !ok || rec2.Scopes[0] != DefaultScope {
		t.Fatalf("GetAccessToken aliased internal Scopes slice: %+v", rec2)
	}
}

func TestStoreTokenCaps(t *testing.T) {
	store, _ := NewStore("")
	base := time.Now().UTC()
	for i := 0; i < maxAccessTokens+25; i++ {
		if err := store.PutTokens(&TokenRecord{
			TokenHash: hashSecret(fmt.Sprintf("access-%d", i)),
			ClientID:  "c1",
			Scopes:    []string{DefaultScope},
			IssuedAt:  base.Add(time.Duration(i) * time.Millisecond),
			ExpiresAt: base.Add(time.Hour),
		}, nil); err != nil {
			t.Fatalf("PutTokens access %d: %v", i, err)
		}
	}
	for i := 0; i < maxRefreshTokens+15; i++ {
		if err := store.PutTokens(nil, &TokenRecord{
			TokenHash: hashSecret(fmt.Sprintf("refresh-%d", i)),
			ClientID:  "c1",
			Scopes:    []string{DefaultScope},
			IssuedAt:  base.Add(time.Duration(i) * time.Millisecond),
			ExpiresAt: base.Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("PutTokens refresh %d: %v", i, err)
		}
	}
	_, a, r := store.Stats()
	if a != maxAccessTokens {
		t.Fatalf("access tokens = %d, want cap %d", a, maxAccessTokens)
	}
	if r != maxRefreshTokens {
		t.Fatalf("refresh tokens = %d, want cap %d", r, maxRefreshTokens)
	}
}

func TestStoreDynamicClientEvictionSkipsBusyClients(t *testing.T) {
	store, _ := NewStore("")
	now := time.Now().UTC()
	for i := 0; i < maxDynamicClients; i++ {
		id := fmt.Sprintf("busy_%03d", i)
		if err := store.PutClient(&Client{
			ClientID:  id,
			Source:    "dcr",
			CreatedAt: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("PutClient %d: %v", i, err)
		}
		if err := store.PutTokens(&TokenRecord{
			TokenHash: hashSecret("tok_" + id),
			ClientID:  id,
			IssuedAt:  now,
			ExpiresAt: now.Add(time.Hour),
		}, nil); err != nil {
			t.Fatalf("PutTokens %d: %v", i, err)
		}
	}
	if err := store.PutClient(&Client{ClientID: "overflow", Source: "dcr", CreatedAt: now}); err == nil {
		t.Fatal("expected PutClient to fail when all 64 dynamic clients have active tokens")
	}
}

func TestStoreRevokeMissingTokenNoWrite(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.dat")
	store, err := NewStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeToken("does-not-exist"); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatal("RevokeToken for nonexistent token should not write state file")
	}
}

func TestStoreReconcileStaticClient(t *testing.T) {
	store, _ := NewStore("")
	if err := store.ReconcileStaticClient(&Client{ClientID: "old-static", Source: "static"}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReconcileStaticClient(&Client{ClientID: "new-static", Source: "static"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.GetClient("old-static"); ok {
		t.Fatal("stale static client was not removed")
	}
	if _, ok := store.GetClient("new-static"); !ok {
		t.Fatal("new static client was not stored")
	}
	if err := store.ReconcileStaticClient(nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.GetClient("new-static"); ok {
		t.Fatal("static client should be removed when config clears it")
	}
}

func TestStoreRevokeClient(t *testing.T) {
	store, _ := NewStore("")
	now := time.Now().UTC()
	_ = store.ReconcileStaticClient(&Client{ClientID: "static-c", Source: "static", CreatedAt: now})
	_ = store.PutClient(&Client{ClientID: "dyn-1", ClientName: "One", Source: "dcr", CreatedAt: now})
	_ = store.PutClient(&Client{ClientID: "dyn-2", ClientName: "Two", Source: "dcr", CreatedAt: now})
	_ = store.PutTokens(
		&TokenRecord{TokenHash: hashSecret("a-1"), ClientID: "dyn-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		&TokenRecord{TokenHash: hashSecret("r-1"), ClientID: "dyn-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	)
	_ = store.PutTokens(
		&TokenRecord{TokenHash: hashSecret("a-2"), ClientID: "dyn-2", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		&TokenRecord{TokenHash: hashSecret("r-2"), ClientID: "dyn-2", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	)
	_ = store.PutTokens(
		&TokenRecord{TokenHash: hashSecret("a-s"), ClientID: "static-c", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		nil,
	)

	// Revoking dyn-1 removes dyn-1 and its tokens, leaving dyn-2 and static-c intact.
	if err := store.RevokeClient("dyn-1"); err != nil {
		t.Fatalf("RevokeClient(dyn-1): %v", err)
	}
	if _, ok := store.GetClient("dyn-1"); ok {
		t.Fatal("dyn-1 should be removed")
	}
	if _, ok := store.GetAccessToken("a-1"); ok {
		t.Fatal("dyn-1 access token should be removed")
	}
	if _, ok := store.GetRefreshToken("r-1"); ok {
		t.Fatal("dyn-1 refresh token should be removed")
	}
	if _, ok := store.GetClient("dyn-2"); !ok {
		t.Fatal("dyn-2 should remain registered")
	}
	if _, ok := store.GetAccessToken("a-2"); !ok {
		t.Fatal("dyn-2 access token should remain")
	}

	// Revoking static client clears its tokens but preserves registration.
	if err := store.RevokeClient("static-c"); err != nil {
		t.Fatalf("RevokeClient(static-c): %v", err)
	}
	if _, ok := store.GetClient("static-c"); !ok {
		t.Fatal("static-c registration should be preserved")
	}
	if _, ok := store.GetAccessToken("a-s"); ok {
		t.Fatal("static-c access token should be cleared")
	}

	// Revoking missing or empty client ID returns ErrClientNotFound.
	if err := store.RevokeClient("missing"); !errors.Is(err, ErrClientNotFound) {
		t.Fatalf("RevokeClient(missing) = %v, want ErrClientNotFound", err)
	}
	if err := store.RevokeClient(""); !errors.Is(err, ErrClientNotFound) {
		t.Fatalf("RevokeClient('') = %v, want ErrClientNotFound", err)
	}
}

func TestStoreRotateRefreshTokenAtomicAndRollback(t *testing.T) {
	store, _ := NewStore("")
	now := time.Now().UTC()
	if err := store.PutClient(&Client{
		ClientID:                "pub-1",
		ClientName:              "Public",
		TokenEndpointAuthMethod: "none",
		Source:                  "dcr",
		CreatedAt:               now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutTokens(
		&TokenRecord{TokenHash: hashSecret("acc-0"), ClientID: "pub-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		&TokenRecord{TokenHash: hashSecret("ref-0"), ClientID: "pub-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	); err != nil {
		t.Fatal(err)
	}

	saveCount := 0
	injectedErr := errors.New("simulated disk full")
	store.saveHook = func() error {
		saveCount++
		return injectedErr
	}

	// Failed save must roll back so ref-0 remains valid and acc-1/ref-1 are NOT in memory.
	err := store.RotateRefreshToken(
		"ref-0",
		&TokenRecord{TokenHash: hashSecret("acc-1"), ClientID: "pub-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		&TokenRecord{TokenHash: hashSecret("ref-1"), ClientID: "pub-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	)
	if !errors.Is(err, injectedErr) {
		t.Fatalf("RotateRefreshToken error = %v, want %v", err, injectedErr)
	}
	if saveCount != 1 {
		t.Fatalf("expected 1 save attempt, got %d", saveCount)
	}
	if _, ok := store.GetRefreshToken("ref-0"); !ok {
		t.Fatal("old refresh token ref-0 was lost after save failure")
	}
	if _, ok := store.GetAccessToken("acc-1"); ok {
		t.Fatal("new access token acc-1 leaked into memory after save failure")
	}
	if _, ok := store.GetRefreshToken("ref-1"); ok {
		t.Fatal("new refresh token ref-1 leaked into memory after save failure")
	}

	// Succeeding rotation performs exactly ONE save and atomically swaps refresh tokens.
	saveCount = 0
	store.saveHook = func() error {
		saveCount++
		return nil
	}
	if err := store.RotateRefreshToken(
		"ref-0",
		&TokenRecord{TokenHash: hashSecret("acc-1"), ClientID: "pub-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		&TokenRecord{TokenHash: hashSecret("ref-1"), ClientID: "pub-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	); err != nil {
		t.Fatalf("RotateRefreshToken success: %v", err)
	}
	if saveCount != 1 {
		t.Fatalf("expected single atomic saveLocked call, got %d", saveCount)
	}
	if _, ok := store.GetRefreshToken("ref-0"); ok {
		t.Fatal("old refresh token ref-0 should have been deleted")
	}
	if _, ok := store.GetAccessToken("acc-1"); !ok {
		t.Fatal("new access token acc-1 missing")
	}
	if _, ok := store.GetRefreshToken("ref-1"); !ok {
		t.Fatal("new refresh token ref-1 missing")
	}
}

func TestStoreAllMutatorsRollbackOnSaveFailure(t *testing.T) {
	store, _ := NewStore("")
	now := time.Now().UTC()
	if err := store.ReconcileStaticClient(&Client{
		ClientID:                "static-1",
		ClientSecretHash:        hashSecret("sec"),
		TokenEndpointAuthMethod: "client_secret_post",
		Source:                  "static",
		CreatedAt:               now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutClient(&Client{
		ClientID:                "dyn-1",
		ClientSecretHash:        hashSecret("dyn-sec"),
		TokenEndpointAuthMethod: "client_secret_post",
		Source:                  "dcr",
		CreatedAt:               now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutTokens(
		&TokenRecord{TokenHash: hashSecret("acc-init"), ClientID: "dyn-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		&TokenRecord{TokenHash: hashSecret("ref-init"), ClientID: "dyn-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	); err != nil {
		t.Fatal(err)
	}

	diskErr := errors.New("disk I/O failure")
	store.saveHook = func() error { return diskErr }

	// 1. ReconcileStaticClient rollback
	if err := store.ReconcileStaticClient(nil); !errors.Is(err, diskErr) {
		t.Fatalf("ReconcileStaticClient = %v, want %v", err, diskErr)
	}
	if _, ok := store.GetClient("static-1"); !ok {
		t.Fatal("ReconcileStaticClient did not roll back deleted static client")
	}

	// 2. PutClient rollback
	if err := store.PutClient(&Client{ClientID: "dyn-new", Source: "dcr", CreatedAt: now}); !errors.Is(err, diskErr) {
		t.Fatalf("PutClient = %v, want %v", err, diskErr)
	}
	if _, ok := store.GetClient("dyn-new"); ok {
		t.Fatal("PutClient did not roll back inserted client")
	}

	// 3. PutTokens rollback
	if err := store.PutTokens(
		&TokenRecord{TokenHash: hashSecret("acc-bad"), ClientID: "dyn-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		nil,
	); !errors.Is(err, diskErr) {
		t.Fatalf("PutTokens = %v, want %v", err, diskErr)
	}
	if _, ok := store.GetAccessToken("acc-bad"); ok {
		t.Fatal("PutTokens did not roll back inserted access token")
	}

	// 4. RefreshTokens rollback
	if err := store.RefreshTokens(
		"ref-init",
		&TokenRecord{TokenHash: hashSecret("acc-ref-bad"), ClientID: "dyn-1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		&TokenRecord{TokenHash: hashSecret("ref-init"), ClientID: "dyn-1", IssuedAt: now, ExpiresAt: now.Add(2 * time.Hour)},
	); !errors.Is(err, diskErr) {
		t.Fatalf("RefreshTokens = %v, want %v", err, diskErr)
	}
	if _, ok := store.GetAccessToken("acc-ref-bad"); ok {
		t.Fatal("RefreshTokens did not roll back inserted access token")
	}

	// 5. RevokeToken rollback
	if err := store.RevokeToken("acc-init"); !errors.Is(err, diskErr) {
		t.Fatalf("RevokeToken = %v, want %v", err, diskErr)
	}
	if _, ok := store.GetAccessToken("acc-init"); !ok {
		t.Fatal("RevokeToken did not roll back deleted access token")
	}

	// 6. RevokeClient rollback
	if err := store.RevokeClient("dyn-1"); !errors.Is(err, diskErr) {
		t.Fatalf("RevokeClient = %v, want %v", err, diskErr)
	}
	if _, ok := store.GetClient("dyn-1"); !ok {
		t.Fatal("RevokeClient did not roll back deleted client")
	}
	if _, ok := store.GetRefreshToken("ref-init"); !ok {
		t.Fatal("RevokeClient did not roll back deleted refresh token")
	}

	// 7. RevokeAll rollback
	if err := store.RevokeAll(); !errors.Is(err, diskErr) {
		t.Fatalf("RevokeAll = %v, want %v", err, diskErr)
	}
	c, a, r := store.Stats()
	if c != 2 || a != 1 || r != 1 {
		t.Fatalf("RevokeAll did not roll back state: Stats() = (%d,%d,%d), want (2,1,1)", c, a, r)
	}
}
