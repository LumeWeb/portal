package core

import (
	"errors"
	"sync"
	"time"
)

// ErrAuthRequestAlreadyExists means a request with the given ID is already stored.
var ErrAuthRequestAlreadyExists = errors.New("auth request already exists")

// AuthRequestStore persists auth requests. The framework ships an in-memory
// implementation first; a DB-backed store can be added later without changing
// callers. Implementations must be safe for concurrent use and must return
// copies, never aliasing mutable state held by the manager or callers.
type AuthRequestStore interface {
	// Create stores a new request. Fails with ErrAuthRequestAlreadyExists if
	// the ID is taken.
	Create(ctx Context, req AuthRequest) error

	// Get retrieves a request by ID. Returns (zero, false) when not found.
	Get(ctx Context, id string) (AuthRequest, bool)

	// Update overwrites the stored request with the given value. Fails when
	// the request does not exist. Status transitions are enforced by the
	// manager, not the store.
	Update(ctx Context, req AuthRequest) error

	// ListActive returns all requests whose status is pending or
	// awaiting_confirmation. Used by the framework poll loop and expiry sweep.
	ListActive(ctx Context) ([]AuthRequest, error)
}

// MemoryAuthRequestStore is the in-memory AuthRequestStore. Suitable for
// single-process deployments and tests; not shared across processes.
// Finalized requests are evicted once they pass their expiry plus
// authRequestRetentionGrace, so memory stays bounded.
type MemoryAuthRequestStore struct {
	mu    sync.RWMutex
	items map[string]AuthRequest
}

// NewMemoryAuthRequestStore creates an empty in-memory store.
func NewMemoryAuthRequestStore() *MemoryAuthRequestStore {
	return &MemoryAuthRequestStore{items: make(map[string]AuthRequest)}
}

func (s *MemoryAuthRequestStore) Create(_ Context, req AuthRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[req.ID]; ok {
		return ErrAuthRequestAlreadyExists
	}
	s.items[req.ID] = req.clone()
	return nil
}

func (s *MemoryAuthRequestStore) Get(_ Context, id string) (AuthRequest, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	req, ok := s.items[id]
	if !ok {
		return AuthRequest{}, false
	}
	return req.clone(), true
}

func (s *MemoryAuthRequestStore) Update(_ Context, req AuthRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[req.ID]; !ok {
		return ErrAuthRequestNotFound
	}
	s.items[req.ID] = req.clone()
	return nil
}

func (s *MemoryAuthRequestStore) ListActive(_ Context) ([]AuthRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	out := make([]AuthRequest, 0, len(s.items))
	for id, req := range s.items {
		if !req.Status.IsActive() && now.After(req.ExpiresAt.Add(authRequestRetentionGrace)) {
			// Past the retention horizon: drop finalized state so memory stays
			// bounded. The manager clears its own bookkeeping on the same tick.
			delete(s.items, id)
			continue
		}
		if req.Status.IsActive() {
			out = append(out, req.clone())
		}
	}
	return out, nil
}
