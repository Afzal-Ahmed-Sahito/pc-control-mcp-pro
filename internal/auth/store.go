package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var (
	ErrRefreshTokenInvalid = errors.New("refresh_token is invalid or expired")
	ErrClientNotFound      = errors.New("client no longer registered")
	ErrCorruptState        = errors.New("oauth state is corrupted or unreadable")
)

// Client represents a registered OAuth 2.1 client (via DCR, CIMD, or static config).
type Client struct {
	ClientID                string    `json:"client_id"`
	ClientSecretHash        string    `json:"client_secret_hash,omitempty"`
	ClientName              string    `json:"client_name,omitempty"`
	RedirectURIs            []string  `json:"redirect_uris"`
	TokenEndpointAuthMethod string    `json:"token_endpoint_auth_method"`
	CreatedAt               time.Time `json:"created_at"`
	Source                  string    `json:"source"` // "dcr", "cimd", "static"
}

// TokenRecord represents an issued access or refresh token stored by SHA-256 hash.
type TokenRecord struct {
	TokenHash  string    `json:"token_hash"`
	ClientID   string    `json:"client_id"`
	ClientName string    `json:"client_name,omitempty"`
	Scopes     []string  `json:"scopes"`
	Resource   string    `json:"resource,omitempty"`
	IssuedAt   time.Time `json:"issued_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type persistedState struct {
	Clients       map[string]*Client      `json:"clients"`
	AccessTokens  map[string]*TokenRecord `json:"access_tokens"`
	RefreshTokens map[string]*TokenRecord `json:"refresh_tokens"`
}

// Store persists OAuth clients and hashed tokens (DPAPI-encrypted on Windows).
type Store struct {
	mu         sync.RWMutex
	filePath   string
	dirCreated bool
	state      persistedState
	saveHook   func() error // optional test hook for simulating persistence failures
}

// NewStore opens or creates the encrypted OAuth state store at filePath.
// If filePath is empty, the store operates in memory only (useful for tests).
func NewStore(filePath string) (*Store, error) {
	s := &Store{
		filePath: filePath,
		state: persistedState{
			Clients:       make(map[string]*Client),
			AccessTokens:  make(map[string]*TokenRecord),
			RefreshTokens: make(map[string]*TokenRecord),
		},
	}
	if filePath == "" {
		return s, nil
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("read oauth state %q: %w", filePath, err)
	}
	if len(data) == 0 {
		return s, nil
	}
	plain, err := unprotectData(data)
	if err != nil {
		return nil, fmt.Errorf("%w: decrypt oauth state %q: %w", ErrCorruptState, filePath, err)
	}
	defer clear(plain)
	if err := json.Unmarshal(plain, &s.state); err != nil {
		return nil, fmt.Errorf("%w: decode oauth state %q: %w", ErrCorruptState, filePath, err)
	}
	if s.state.Clients == nil {
		s.state.Clients = make(map[string]*Client)
	}
	if s.state.AccessTokens == nil {
		s.state.AccessTokens = make(map[string]*TokenRecord)
	}
	if s.state.RefreshTokens == nil {
		s.state.RefreshTokens = make(map[string]*TokenRecord)
	}
	s.pruneExpiredLocked()
	return s, nil
}

func (s *Store) snapshotLocked() persistedState {
	return persistedState{
		Clients:       maps.Clone(s.state.Clients),
		AccessTokens:  maps.Clone(s.state.AccessTokens),
		RefreshTokens: maps.Clone(s.state.RefreshTokens),
	}
}

func (s *Store) saveLocked() error {
	if s.saveHook != nil {
		if err := s.saveHook(); err != nil {
			return err
		}
	}
	if s.filePath == "" {
		return nil
	}
	dir := filepath.Dir(s.filePath)
	if !s.dirCreated {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create state dir: %w", err)
		}
		s.dirCreated = true
	}
	plain, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	defer clear(plain)
	enc, err := protectData(plain)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "oauth_state.*.tmp")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	_ = f.Chmod(0o600)
	if _, err := f.Write(enc); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.filePath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (s *Store) pruneExpiredLocked() {
	now := time.Now()
	for k, t := range s.state.AccessTokens {
		if now.After(t.ExpiresAt) {
			delete(s.state.AccessTokens, k)
		}
	}
	for k, t := range s.state.RefreshTokens {
		if now.After(t.ExpiresAt) {
			delete(s.state.RefreshTokens, k)
		}
	}
}

const (
	maxDynamicClients = 64
	maxAccessTokens   = 256
	maxRefreshTokens  = 128
)

func cloneClient(c *Client) *Client {
	if c == nil {
		return nil
	}
	cp := *c
	if c.RedirectURIs != nil {
		cp.RedirectURIs = append([]string(nil), c.RedirectURIs...)
	}
	return &cp
}

func cloneTokenRecord(t *TokenRecord) *TokenRecord {
	if t == nil {
		return nil
	}
	cp := *t
	if t.Scopes != nil {
		cp.Scopes = append([]string(nil), t.Scopes...)
	}
	return &cp
}

func capTokenMapLocked(m map[string]*TokenRecord, limit int) {
	for len(m) >= limit {
		var oldestKey string
		var oldestRec *TokenRecord
		for k, rec := range m {
			if oldestKey == "" || rec.IssuedAt.Before(oldestRec.IssuedAt) ||
				(rec.IssuedAt.Equal(oldestRec.IssuedAt) && rec.ExpiresAt.Before(oldestRec.ExpiresAt)) {
				oldestKey = k
				oldestRec = rec
			}
		}
		if oldestKey == "" {
			return
		}
		delete(m, oldestKey)
	}
}

// ReconcileStaticClient synchronizes the single configured static client, removing
// any stale static clients left over from previous configurations.
func (s *Store) ReconcileStaticClient(c *Client) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prevClients := maps.Clone(s.state.Clients)
	changed := false
	for id, existing := range s.state.Clients {
		if existing != nil && existing.Source == "static" {
			if c == nil || id != c.ClientID {
				delete(s.state.Clients, id)
				changed = true
			}
		}
	}
	if c != nil {
		existing, ok := s.state.Clients[c.ClientID]
		if !ok || existing == nil ||
			existing.ClientSecretHash != c.ClientSecretHash ||
			existing.TokenEndpointAuthMethod != c.TokenEndpointAuthMethod ||
			existing.ClientName != c.ClientName ||
			existing.Source != c.Source {
			s.state.Clients[c.ClientID] = cloneClient(c)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := s.saveLocked(); err != nil {
		s.state.Clients = prevClients
		return err
	}
	return nil
}

func (s *Store) PutClient(c *Client) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.snapshotLocked()
	if _, exists := s.state.Clients[c.ClientID]; !exists && c.Source != "static" {
		s.pruneExpiredLocked()
		dynamicCount := 0
		for _, existing := range s.state.Clients {
			if existing != nil && existing.Source != "static" {
				dynamicCount++
			}
		}
		if dynamicCount >= maxDynamicClients {
			// Evict the oldest dynamic client that has no active access or refresh tokens.
			activeClients := make(map[string]struct{})
			for _, t := range s.state.AccessTokens {
				activeClients[t.ClientID] = struct{}{}
			}
			for _, t := range s.state.RefreshTokens {
				activeClients[t.ClientID] = struct{}{}
			}
			var oldestID string
			var oldestAt time.Time
			for id, existing := range s.state.Clients {
				if existing == nil || existing.Source == "static" {
					continue
				}
				if _, busy := activeClients[id]; busy {
					continue
				}
				if oldestID == "" || existing.CreatedAt.Before(oldestAt) {
					oldestID = id
					oldestAt = existing.CreatedAt
				}
			}
			if oldestID == "" {
				s.state = prev
				return errors.New("maximum number of registered OAuth clients reached")
			}
			delete(s.state.Clients, oldestID)
		}
	}
	s.state.Clients[c.ClientID] = cloneClient(c)
	if err := s.saveLocked(); err != nil {
		s.state = prev
		return err
	}
	return nil
}

func (s *Store) GetClient(clientID string) (*Client, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.state.Clients[clientID]
	if !ok || c == nil {
		return nil, false
	}
	return cloneClient(c), true
}

func (s *Store) ListClients() []*Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Client, 0, len(s.state.Clients))
	for _, c := range s.state.Clients {
		if c == nil {
			continue
		}
		out = append(out, cloneClient(c))
	}
	return out
}

func (s *Store) PutTokens(access, refresh *TokenRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.snapshotLocked()
	s.pruneExpiredLocked()
	if err := s.putTokensLocked(access, refresh); err != nil {
		s.state = prev
		return err
	}
	return nil
}

// RefreshTokens revalidates and preserves a confidential client's refresh
// token under the same lock as revocation so a stale read cannot undo it.
func (s *Store) RefreshTokens(rawRefresh string, access, refresh *TokenRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.snapshotLocked()
	s.pruneExpiredLocked()

	h := hashSecret(rawRefresh)
	existing, ok := s.state.RefreshTokens[h]
	if !ok || existing == nil || time.Now().After(existing.ExpiresAt) ||
		refresh == nil || refresh.TokenHash != h || existing.ClientID != refresh.ClientID {
		s.state = prev
		return ErrRefreshTokenInvalid
	}
	client, ok := s.state.Clients[existing.ClientID]
	if !ok || client == nil {
		s.state = prev
		return ErrClientNotFound
	}
	if !isConfidentialClient(client) {
		s.state = prev
		return ErrRefreshTokenInvalid
	}
	if err := s.putTokensLocked(access, refresh); err != nil {
		s.state = prev
		return err
	}
	return nil
}

// RotateRefreshToken atomically validates and deletes rawRefresh, inserts the new
// access and refresh tokens, and persists state in a single write. On persistence
// failure, in-memory state is rolled back so the old refresh token is not lost.
func (s *Store) RotateRefreshToken(rawRefresh string, access, newRefresh *TokenRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.snapshotLocked()
	s.pruneExpiredLocked()

	h := hashSecret(rawRefresh)
	existing, ok := s.state.RefreshTokens[h]
	if !ok || existing == nil || time.Now().After(existing.ExpiresAt) {
		s.state = prev
		return ErrRefreshTokenInvalid
	}
	if access != nil && existing.ClientID != access.ClientID {
		s.state = prev
		return ErrRefreshTokenInvalid
	}
	if newRefresh != nil && existing.ClientID != newRefresh.ClientID {
		s.state = prev
		return ErrRefreshTokenInvalid
	}
	client, ok := s.state.Clients[existing.ClientID]
	if !ok || client == nil {
		s.state = prev
		return ErrClientNotFound
	}
	delete(s.state.RefreshTokens, h)
	if err := s.putTokensLocked(access, newRefresh); err != nil {
		s.state = prev
		return err
	}
	return nil
}

func (s *Store) putTokensLocked(access, refresh *TokenRecord) error {
	prevAccess := maps.Clone(s.state.AccessTokens)
	prevRefresh := maps.Clone(s.state.RefreshTokens)
	if access != nil {
		if _, exists := s.state.AccessTokens[access.TokenHash]; !exists {
			capTokenMapLocked(s.state.AccessTokens, maxAccessTokens)
		}
		s.state.AccessTokens[access.TokenHash] = cloneTokenRecord(access)
	}
	if refresh != nil {
		if _, exists := s.state.RefreshTokens[refresh.TokenHash]; !exists {
			capTokenMapLocked(s.state.RefreshTokens, maxRefreshTokens)
		}
		s.state.RefreshTokens[refresh.TokenHash] = cloneTokenRecord(refresh)
	}
	if err := s.saveLocked(); err != nil {
		s.state.AccessTokens = prevAccess
		s.state.RefreshTokens = prevRefresh
		return err
	}
	return nil
}

func (s *Store) GetAccessToken(rawToken string) (*TokenRecord, bool) {
	h := hashSecret(rawToken)
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.state.AccessTokens[h]
	if !ok || rec == nil {
		return nil, false
	}
	return cloneTokenRecord(rec), true
}

// LookupAccessTokenWithClient returns a valid non-expired access token and its client under a single read lock.
func (s *Store) LookupAccessTokenWithClient(rawToken string) (*TokenRecord, *Client, bool) {
	h := hashSecret(rawToken)
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.state.AccessTokens[h]
	if !ok || rec == nil || time.Now().After(rec.ExpiresAt) {
		return nil, nil, false
	}
	var cl *Client
	if c, found := s.state.Clients[rec.ClientID]; found && c != nil {
		cl = cloneClient(c)
	}
	return cloneTokenRecord(rec), cl, true
}

func (s *Store) GetRefreshToken(rawToken string) (*TokenRecord, bool) {
	h := hashSecret(rawToken)
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.state.RefreshTokens[h]
	if !ok || rec == nil {
		return nil, false
	}
	return cloneTokenRecord(rec), true
}

func (s *Store) ConsumeRefreshToken(rawToken string) (*TokenRecord, bool, error) {
	h := hashSecret(rawToken)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.RefreshTokens[h]
	if !ok || rec == nil {
		return nil, false, nil
	}
	delete(s.state.RefreshTokens, h)
	if err := s.saveLocked(); err != nil {
		// Restore in-memory state if persistence failed so memory and disk stay consistent.
		s.state.RefreshTokens[h] = rec
		return nil, false, err
	}
	return cloneTokenRecord(rec), true, nil
}

func (s *Store) RevokeToken(rawToken string) error {
	h := hashSecret(rawToken)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, hasAccess := s.state.AccessTokens[h]
	_, hasRefresh := s.state.RefreshTokens[h]
	if !hasAccess && !hasRefresh {
		return nil
	}
	prev := s.snapshotLocked()
	delete(s.state.AccessTokens, h)
	delete(s.state.RefreshTokens, h)
	if err := s.saveLocked(); err != nil {
		s.state = prev
		return err
	}
	return nil
}

// RevokeClient revokes all access and refresh tokens for clientID and deletes
// the client registration unless it is a static client.
func (s *Store) RevokeClient(clientID string) error {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return ErrClientNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.snapshotLocked()
	changed := false
	client, exists := s.state.Clients[clientID]
	if exists && (client == nil || client.Source != "static") {
		delete(s.state.Clients, clientID)
		changed = true
	}
	for k, t := range s.state.AccessTokens {
		if t != nil && t.ClientID == clientID {
			delete(s.state.AccessTokens, k)
			changed = true
		}
	}
	for k, t := range s.state.RefreshTokens {
		if t != nil && t.ClientID == clientID {
			delete(s.state.RefreshTokens, k)
			changed = true
		}
	}
	if !changed {
		if exists {
			return nil
		}
		return ErrClientNotFound
	}
	if err := s.saveLocked(); err != nil {
		s.state = prev
		return err
	}
	return nil
}

// RevokeAll invalidates all tokens and clears all non-static clients.
func (s *Store) RevokeAll() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.snapshotLocked()
	s.state.AccessTokens = make(map[string]*TokenRecord)
	s.state.RefreshTokens = make(map[string]*TokenRecord)
	for id, c := range s.state.Clients {
		if c == nil || c.Source != "static" {
			delete(s.state.Clients, id)
		}
	}
	if err := s.saveLocked(); err != nil {
		s.state = prev
		return err
	}
	return nil
}

// Stats returns counts of registered clients and active (non-expired) tokens without mutating state.
func (s *Store) Stats() (clients, accessTokens, refreshTokens int) {
	now := time.Now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	clients = len(s.state.Clients)
	for _, t := range s.state.AccessTokens {
		if t != nil && !now.After(t.ExpiresAt) {
			accessTokens++
		}
	}
	for _, t := range s.state.RefreshTokens {
		if t != nil && !now.After(t.ExpiresAt) {
			refreshTokens++
		}
	}
	return clients, accessTokens, refreshTokens
}

func hashSecret(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomToken(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
