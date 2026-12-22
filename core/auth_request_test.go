package core

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.lumeweb.com/portal/build"
)

// fakeFlow is a minimal AuthFlow for testing.
type fakeFlow struct {
	flowType string

	createFn func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error)
	pollFn   func(ctx Context, id string) (string, error)

	terminal []string

	mu       sync.Mutex
	pollIDs  []string
	pollErrs int
}

func (f *fakeFlow) Type() string { return f.flowType }

func (f *fakeFlow) Create(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
	if f.createFn != nil {
		return f.createFn(ctx, opts)
	}
	return json.RawMessage(`{"hint":"fake"}`), time.Time{}, nil
}

func (f *fakeFlow) Poll(ctx Context, id string) (string, error) {
	f.mu.Lock()
	f.pollIDs = append(f.pollIDs, id)
	f.mu.Unlock()
	if f.pollFn != nil {
		return f.pollFn(ctx, id)
	}
	return "", nil
}

func (f *fakeFlow) TerminalOutcomes() []string { return f.terminal }

func newTestManager(t *testing.T) (*AuthRequestManager, *MemoryAuthRequestStore, *fakeFlow) {
	t.Helper()
	ResetAuthFlows()
	t.Cleanup(ResetAuthFlows)

	flow := &fakeFlow{flowType: "test-flow", terminal: []string{"confirmed"}}
	RegisterAuthFlow(flow.flowType, flow)

	store := NewMemoryAuthRequestStore()
	mgr := NewAuthRequestManager(store, AuthRequestConfig{}, nil)
	return mgr, store, flow
}

// payloaderFlow wraps a fakeFlow and implements AuthFlowCompletionPayloader so
// tests can exercise the optional completion-payload path.
type payloaderFlow struct {
	*fakeFlow
	payloadFn func(ctx Context, id string) (json.RawMessage, error)
}

func (f *payloaderFlow) CompletionPayload(ctx Context, id string) (json.RawMessage, error) {
	if f.payloadFn != nil {
		return f.payloadFn(ctx, id)
	}
	return nil, nil
}

func newPayloaderManager(t *testing.T) (*AuthRequestManager, *payloaderFlow) {
	t.Helper()
	ResetAuthFlows()
	t.Cleanup(ResetAuthFlows)

	inner := &fakeFlow{flowType: "pay-flow", terminal: []string{"confirmed"}}
	pf := &payloaderFlow{fakeFlow: inner}
	RegisterAuthFlow(inner.flowType, pf)

	store := NewMemoryAuthRequestStore()
	mgr := NewAuthRequestManager(store, AuthRequestConfig{}, nil)
	return mgr, pf
}

// cleanupFlow wraps a fakeFlow and implements AuthFlowRequestCleanup so tests
// can observe framework-driven pending-state cleanup.
type cleanupFlow struct {
	*fakeFlow
	cleanupFn func(ctx Context, id string) error
}

func (f *cleanupFlow) CleanupRequest(ctx Context, id string) error {
	if f.cleanupFn != nil {
		return f.cleanupFn(ctx, id)
	}
	return nil
}

// failingCreateStore fails Create so tests can exercise the path where the
// flow already ran but the request was never persisted.
type failingCreateStore struct {
	*MemoryAuthRequestStore
	err error
}

func (s *failingCreateStore) Create(ctx Context, req AuthRequest) error { return s.err }

func TestAuthRequestCompletionPayloadHangFailsClosed(t *testing.T) {
	mgr, pf := newPayloaderManager(t)
	inner := pf.fakeFlow
	mgr.cfg.PollTimeout = 50 * time.Millisecond

	bad, badToken, err := mgr.Create(nil, "pay-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	good, _, err := mgr.Create(nil, "pay-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	inner.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }
	pf.payloadFn = func(ctx Context, id string) (json.RawMessage, error) {
		if id == bad.ID {
			select {} // ignore every cancellation; the manager must still bound it
		}
		return json.RawMessage(`{"ok":true}`), nil
	}

	dispatched := map[string]AuthRequest{}
	mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatched[r.ID] = r }

	// The hung payload must not stall Tick: each tick returns on its own.
	for i := 0; i < 3; i++ { // PollFailureThreshold default is 3
		done := make(chan struct{})
		go func() { mgr.Tick(nil); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Tick stalled on an unbounded completion payload")
		}
	}

	if r, ok := dispatched[good.ID]; !ok || string(r.AssertedIdentity) != `{"ok":true}` {
		t.Errorf("healthy request did not complete with its payload: %+v", dispatched[good.ID])
	}
	if _, ok := dispatched[bad.ID]; ok {
		t.Error("hung request was dispatched despite an unusable payload")
	}
	got, _ := mgr.Get(nil, bad.ID, badToken)
	if got.Status != AuthRequestStatusExpired {
		t.Fatalf("hung request status = %q, want expired", got.Status)
	}
}

func TestAuthRequestCreateFailureCleansPendingState(t *testing.T) {
	t.Run("cleanup hook called", func(t *testing.T) {
		ResetAuthFlows()
		t.Cleanup(ResetAuthFlows)

		var seenID string
		inner := &fakeFlow{flowType: "clean-flow", terminal: []string{"confirmed"}}
		inner.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
			seenID, _ = opts[AuthOptRequestID].(string)
			return nil, time.Now().Add(time.Hour), nil
		}
		flow := &cleanupFlow{fakeFlow: inner}
		RegisterAuthFlow(inner.flowType, flow)

		var cleanedID string
		flow.cleanupFn = func(ctx Context, id string) error {
			cleanedID = id
			return nil
		}

		storeErr := errors.New("disk on fire")
		mgr := NewAuthRequestManager(&failingCreateStore{MemoryAuthRequestStore: NewMemoryAuthRequestStore(), err: storeErr}, AuthRequestConfig{}, nil)

		if _, _, err := mgr.Create(nil, "clean-flow", nil); !errors.Is(err, storeErr) {
			t.Fatalf("create error = %v, want the store failure", err)
		}
		if cleanedID != seenID || cleanedID == "" {
			t.Errorf("cleanup called with id %q, want request id %q", cleanedID, seenID)
		}
	})

	t.Run("no cleanup hook", func(t *testing.T) {
		ResetAuthFlows()
		t.Cleanup(ResetAuthFlows)

		inner := &fakeFlow{flowType: "plain-flow", terminal: []string{"confirmed"}}
		RegisterAuthFlow(inner.flowType, inner)

		storeErr := errors.New("disk on fire")
		mgr := NewAuthRequestManager(&failingCreateStore{MemoryAuthRequestStore: NewMemoryAuthRequestStore(), err: storeErr}, AuthRequestConfig{}, nil)

		if _, _, err := mgr.Create(nil, "plain-flow", nil); !errors.Is(err, storeErr) {
			t.Fatalf("create error = %v, want the store failure", err)
		}
	})
}

func TestAuthRequestCleanupHangDoesNotStallCreate(t *testing.T) {
	ResetAuthFlows()
	t.Cleanup(ResetAuthFlows)

	inner := &fakeFlow{flowType: "hang-clean-flow", terminal: []string{"confirmed"}}
	flow := &cleanupFlow{fakeFlow: inner}
	RegisterAuthFlow(inner.flowType, flow)
	flow.cleanupFn = func(ctx Context, id string) error {
		select {} // ignore cancellation; Create must still bound the cleanup
	}

	mgr := NewAuthRequestManager(&failingCreateStore{MemoryAuthRequestStore: NewMemoryAuthRequestStore(), err: errors.New("boom")}, AuthRequestConfig{}, nil)
	mgr.cfg.PollTimeout = 50 * time.Millisecond

	done := make(chan struct{})
	go func() {
		_, _, _ = mgr.Create(nil, "hang-clean-flow", nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Create stalled on an unbounded pending-state cleanup")
	}
}

func TestAuthRequestTerminalTransitionsReleasePendingState(t *testing.T) {
	t.Run("expired", func(t *testing.T) {
		ResetAuthFlows()
		t.Cleanup(ResetAuthFlows)

		inner := &fakeFlow{flowType: "rel-flow", terminal: []string{"confirmed"}}
		flow := &cleanupFlow{fakeFlow: inner}
		RegisterAuthFlow(inner.flowType, flow)

		var cleanedID string
		flow.cleanupFn = func(ctx Context, id string) error {
			cleanedID = id
			return nil
		}

		mgr := NewAuthRequestManager(NewMemoryAuthRequestStore(), AuthRequestConfig{}, nil)
		req, token, err := mgr.Create(nil, "rel-flow", nil)
		if err != nil {
			t.Fatalf("create failed: %v", err)
		}
		inner.pollFn = func(ctx Context, id string) (string, error) { return "", errors.New("source down") }

		for i := 0; i < 3; i++ { // PollFailureThreshold default is 3
			mgr.Tick(nil)
		}
		got, _ := mgr.Get(nil, req.ID, token)
		if got.Status != AuthRequestStatusExpired {
			t.Fatalf("status = %q, want expired", got.Status)
		}
		if cleanedID != req.ID {
			t.Errorf("cleanup called with id %q, want request id %q", cleanedID, req.ID)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		ResetAuthFlows()
		t.Cleanup(ResetAuthFlows)

		inner := &fakeFlow{flowType: "rel-flow", terminal: []string{"confirmed"}}
		flow := &cleanupFlow{fakeFlow: inner}
		RegisterAuthFlow(inner.flowType, flow)

		var cleanedID string
		flow.cleanupFn = func(ctx Context, id string) error {
			cleanedID = id
			return nil
		}

		mgr := NewAuthRequestManager(NewMemoryAuthRequestStore(), AuthRequestConfig{}, nil)
		req, token, err := mgr.Create(nil, "rel-flow", nil)
		if err != nil {
			t.Fatalf("create failed: %v", err)
		}
		if err := mgr.Cancel(nil, req.ID, token); err != nil {
			t.Fatalf("cancel failed: %v", err)
		}
		got, _ := mgr.Get(nil, req.ID, token)
		if got.Status != AuthRequestStatusCancelled {
			t.Fatalf("status = %q, want cancelled", got.Status)
		}
		if cleanedID != req.ID {
			t.Errorf("cleanup called with id %q, want request id %q", cleanedID, req.ID)
		}
	})

	t.Run("expired during a blocking poll", func(t *testing.T) {
		ResetAuthFlows()
		t.Cleanup(ResetAuthFlows)

		inner := &fakeFlow{flowType: "rel-flow", terminal: []string{"confirmed"}}
		flow := &cleanupFlow{fakeFlow: inner}
		RegisterAuthFlow(inner.flowType, flow)

		var cleanedID string
		flow.cleanupFn = func(ctx Context, id string) error {
			cleanedID = id
			return nil
		}

		store := NewMemoryAuthRequestStore()
		mgr := NewAuthRequestManager(store, AuthRequestConfig{}, nil)
		req, token, err := mgr.Create(nil, "rel-flow", nil)
		if err != nil {
			t.Fatalf("create failed: %v", err)
		}

		// Expiry lands while the terminal poll is in flight, so completion
		// must fail closed and release pending state.
		stale, _ := store.Get(nil, req.ID)
		stale.ExpiresAt = time.Now().Add(100 * time.Millisecond)
		if err := store.Update(nil, stale); err != nil {
			t.Fatalf("store update failed: %v", err)
		}
		inner.pollFn = func(ctx Context, id string) (string, error) {
			time.Sleep(300 * time.Millisecond)
			return "confirmed", nil
		}

		mgr.Tick(nil)

		got, _ := mgr.Get(nil, req.ID, token)
		if got.Status != AuthRequestStatusExpired {
			t.Fatalf("status = %q, want expired", got.Status)
		}
		if cleanedID != req.ID {
			t.Errorf("cleanup called with id %q, want request id %q", cleanedID, req.ID)
		}
	})
}

func TestAuthRequestTerminalCleanupDoesNotHoldManagerLock(t *testing.T) {
	ResetAuthFlows()
	t.Cleanup(ResetAuthFlows)

	inner := &fakeFlow{flowType: "lock-flow", terminal: []string{"confirmed"}}
	flow := &cleanupFlow{fakeFlow: inner}
	RegisterAuthFlow(inner.flowType, flow)
	hangStarted := make(chan struct{})
	flow.cleanupFn = func(ctx Context, id string) error {
		close(hangStarted)
		select {} // hang; the manager must still serve other operations
	}

	mgr := NewAuthRequestManager(NewMemoryAuthRequestStore(), AuthRequestConfig{}, nil)
	mgr.cfg.PollTimeout = 400 * time.Millisecond

	target, targetToken, err := mgr.Create(nil, "lock-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	probe, probeToken, err := mgr.Create(nil, "lock-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	cancelDone := make(chan error, 1)
	go func() { cancelDone <- mgr.Cancel(nil, target.ID, targetToken) }()

	// Wait until the cleanup is demonstrably hanging inside Cancel so the
	// probe below cannot race ahead of it.
	select {
	case <-hangStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Cancel never reached the pending-state cleanup")
	}

	// While the cleanup hangs, the manager must still serve a concurrent Get:
	// m.mu cannot be held across a bounded plugin call. The watchdog is well
	// under PollTimeout, so a lock-holding implementation cannot slip past it.
	probeDone := make(chan struct{})
	go func() {
		_, _ = mgr.Get(nil, probe.ID, probeToken)
		close(probeDone)
	}()
	select {
	case <-probeDone:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("manager lock held across a hung cleanup")
	}

	select {
	case err := <-cancelDone:
		if err != nil {
			t.Fatalf("cancel failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Cancel stalled on a hung cleanup")
	}
}

func TestAuthRequestCreateInjectsRequestID(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	var seenOpts map[string]any
	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		seenOpts = opts
		return nil, time.Now().Add(time.Hour), nil
	}

	callerOpts := map[string]any{AuthOptRequestID: "caller-garbage", "username": "alice"}
	req, _, err := mgr.Create(nil, "test-flow", callerOpts)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if got := seenOpts[AuthOptRequestID]; got != req.ID {
		t.Errorf("flow received requestID %v, want %q", got, req.ID)
	}
	if callerOpts[AuthOptRequestID] != "caller-garbage" {
		t.Error("caller's options map was mutated")
	}

	// A nil options map still receives the injected id.
	seenOpts = nil
	req2, _, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create with nil opts failed: %v", err)
	}
	if seenOpts == nil || seenOpts[AuthOptRequestID] != req2.ID {
		t.Errorf("flow did not receive requestID for nil opts: %v", seenOpts)
	}
}

func TestAuthRequestCompletionWithoutPayloaderKeepsCreateIdentity(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, token, err := mgr.Create(nil, "test-flow", map[string]any{AuthOptAssertedIdentity: json.RawMessage(`{"sub":"create-time"}`)})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var dispatched AuthRequest
	mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatched = r }
	flow.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }

	mgr.Tick(nil)

	if dispatched.Status != AuthRequestStatusCompleted {
		t.Fatalf("dispatched status = %q, want completed", dispatched.Status)
	}
	if string(dispatched.AssertedIdentity) != `{"sub":"create-time"}` {
		t.Errorf("dispatched identity = %s, want create-time value intact", dispatched.AssertedIdentity)
	}
	got, _ := mgr.Get(nil, req.ID, token)
	if got.Status != AuthRequestStatusCompleted {
		t.Errorf("stored status = %q, want completed", got.Status)
	}
}

func TestAuthRequestCompletionPayloadLandsInAssertedIdentity(t *testing.T) {
	mgr, pf := newPayloaderManager(t)
	inner := pf.fakeFlow

	req, token, err := mgr.Create(nil, "pay-flow", map[string]any{AuthOptAssertedIdentity: json.RawMessage(`{"sub":"create-time"}`)})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	inner.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }
	pf.payloadFn = func(ctx Context, id string) (json.RawMessage, error) {
		return json.RawMessage(`{"type":"key","key":"abc"}`), nil
	}

	var dispatched AuthRequest
	mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatched = r }
	mgr.Tick(nil)

	if dispatched.ID != req.ID {
		t.Fatalf("dispatched wrong request: %+v", dispatched)
	}
	if string(dispatched.AssertedIdentity) != `{"type":"key","key":"abc"}` {
		t.Errorf("dispatched identity = %s, want payload", dispatched.AssertedIdentity)
	}
	got, _ := mgr.Get(nil, req.ID, token)
	if string(got.AssertedIdentity) != `{"type":"key","key":"abc"}` {
		t.Errorf("stored identity = %s, want payload", got.AssertedIdentity)
	}
}

func TestAuthRequestCompletionPayloadEmptyKeepsCreateIdentity(t *testing.T) {
	mgr, pf := newPayloaderManager(t)
	inner := pf.fakeFlow

	req, token, err := mgr.Create(nil, "pay-flow", map[string]any{AuthOptAssertedIdentity: json.RawMessage(`{"sub":"create-time"}`)})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var dispatched AuthRequest
	mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatched = r }
	inner.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }
	pf.payloadFn = func(ctx Context, id string) (json.RawMessage, error) { return nil, nil }

	mgr.Tick(nil)

	if dispatched.Status != AuthRequestStatusCompleted {
		t.Fatalf("dispatched status = %q, want completed", dispatched.Status)
	}
	if string(dispatched.AssertedIdentity) != `{"sub":"create-time"}` {
		t.Errorf("dispatched identity = %s, want create-time value intact", dispatched.AssertedIdentity)
	}
	got, _ := mgr.Get(nil, req.ID, token)
	if string(got.AssertedIdentity) != `{"sub":"create-time"}` {
		t.Errorf("stored identity = %s, want create-time value intact", got.AssertedIdentity)
	}
}

func TestAuthRequestCompletionPayloadFailureFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func(ctx Context, id string) (json.RawMessage, error)
	}{
		{
			name: "error",
			fn: func(ctx Context, id string) (json.RawMessage, error) {
				return nil, errors.New("payload source unreachable")
			},
		},
		{
			name: "panic",
			fn:   func(ctx Context, id string) (json.RawMessage, error) { panic("payload exploded") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, pf := newPayloaderManager(t)
			inner := pf.fakeFlow

			req, token, err := mgr.Create(nil, "pay-flow", nil)
			if err != nil {
				t.Fatalf("create failed: %v", err)
			}

			var dispatched int
			mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatched++ }
			inner.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }
			pf.payloadFn = tc.fn

			// The first terminal poll must not complete: the payload is unusable.
			mgr.Tick(nil)
			got, _ := mgr.Get(nil, req.ID, token)
			if got.Status == AuthRequestStatusCompleted {
				t.Error("request completed despite unusable completion payload")
			}

			for i := 0; i < 3; i++ { // PollFailureThreshold default is 3
				mgr.Tick(nil)
			}
			got, _ = mgr.Get(nil, req.ID, token)
			if got.Status != AuthRequestStatusExpired {
				t.Fatalf("status = %q, want expired after repeated payload failures", got.Status)
			}
			if dispatched != 0 {
				t.Errorf("dispatched %d times, want zero", dispatched)
			}
		})
	}
}

func TestAuthRequestCreate(t *testing.T) {
	mgr, _, _ := newTestManager(t)

	req, token, err := mgr.Create(nil, "test-flow", map[string]any{
		"username":              "alice",
		AuthOptAssertedIdentity: json.RawMessage(`{"sub":"user-1"}`),
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	if req.ID == "" || token == "" {
		t.Fatal("expected id and capability token")
	}
	if len(req.ID) < 32 || len(token) < 32 {
		t.Fatalf("id/token too short to be unguessable: id=%d token=%d", len(req.ID), len(token))
	}
	if req.Status != AuthRequestStatusPending {
		t.Errorf("status = %q, want pending", req.Status)
	}
	if !req.ExpiresAt.After(req.CreatedAt) {
		t.Errorf("expected default TTL expiry in the future, got expiresAt=%v createdAt=%v", req.ExpiresAt, req.CreatedAt)
	}
	if string(req.AssertedIdentity) != `{"sub":"user-1"}` {
		t.Errorf("asserted identity not preserved: %s", req.AssertedIdentity)
	}

	// Two requests must never collide.
	req2, token2, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("second create failed: %v", err)
	}
	if req2.ID == req.ID || token2 == token {
		t.Fatal("ids/tokens must be unguessable and unique")
	}
}

func TestAuthRequestCreate_UnregisteredFlow(t *testing.T) {
	mgr, store, _ := newTestManager(t)

	_, _, err := mgr.Create(nil, "nope", nil)
	if !errors.Is(err, ErrAuthFlowNotRegistered) {
		t.Fatalf("expected ErrAuthFlowNotRegistered, got %v", err)
	}
	if active, _ := store.ListActive(nil); len(active) != 0 {
		t.Fatal("no request may be created when the flow is unregistered (fail closed)")
	}
}

func TestAuthRequestCreate_FlowErrorCreatesNothing(t *testing.T) {
	ResetAuthFlows()
	t.Cleanup(ResetAuthFlows)

	flow := &fakeFlow{
		flowType: "broken-flow",
		createFn: func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
			return nil, time.Time{}, errors.New("presentation unavailable")
		},
	}
	RegisterAuthFlow(flow.flowType, flow)

	mgr := NewAuthRequestManager(NewMemoryAuthRequestStore(), AuthRequestConfig{}, nil)
	if _, _, err := mgr.Create(nil, "broken-flow", nil); err == nil {
		t.Fatal("expected create error")
	}
	if active, _ := mgr.store.ListActive(nil); len(active) != 0 {
		t.Fatal("failed create must not store a request")
	}
}

func TestAuthRequestExpiry(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(-time.Second), nil // already expired at birth
	}

	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	mgr.Tick(nil)

	got, err := mgr.Get(nil, req.ID, token)
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if got.Status != AuthRequestStatusExpired {
		t.Errorf("status = %q, want expired", got.Status)
	}
	if got.Outcome != "" {
		t.Errorf("expired request must not carry an outcome, got %q", got.Outcome)
	}

	// The poll loop must never touch an expired request.
	flow.mu.Lock()
	polls := len(flow.pollIDs)
	flow.mu.Unlock()
	if polls != 0 {
		t.Fatalf("expired request was polled %d times", polls)
	}
}

func TestAuthRequestExpiryDoesNotOverwriteCompletion(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	// Complete first via a terminal outcome on a far-future expiry.
	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var dispatched []AuthRequest
	mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatched = append(dispatched, r) }
	flow.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }

	mgr.Tick(nil)
	mgr.Tick(nil) // second tick after completion: expiry sweep must not resurrect/overwrite

	got, err := mgr.Get(nil, req.ID, token)
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if got.Status != AuthRequestStatusCompleted {
		t.Errorf("status = %q, want completed", got.Status)
	}
}

func TestAuthRequestCancel(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	if err := mgr.Cancel(nil, req.ID, "wrong-token"); !errors.Is(err, ErrAuthRequestScopeDenied) {
		t.Errorf("cancel with wrong token = %v, want scope denied", err)
	}
	if err := mgr.Cancel(nil, req.ID, ""); !errors.Is(err, ErrAuthRequestScopeDenied) {
		t.Errorf("cancel without token = %v, want scope denied", err)
	}

	if err := mgr.Cancel(nil, req.ID, token); err != nil {
		t.Fatalf("cancel failed: %v", err)
	}
	got, err := mgr.Get(nil, req.ID, token)
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if got.Status != AuthRequestStatusCancelled {
		t.Errorf("status = %q, want cancelled", got.Status)
	}

	// Idempotent re-cancel.
	if err := mgr.Cancel(nil, req.ID, token); err != nil {
		t.Errorf("re-cancel should be idempotent, got %v", err)
	}

	// Poll loop skips cancelled requests.
	mgr.Tick(nil)
	flow.mu.Lock()
	polls := len(flow.pollIDs)
	flow.mu.Unlock()
	if polls != 0 {
		t.Fatalf("cancelled request was polled %d times", polls)
	}
}

func TestAuthRequestCancelFinalized(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	flow.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }
	mgr.Tick(nil)

	if err := mgr.Cancel(nil, req.ID, token); !errors.Is(err, ErrAuthRequestFinalized) {
		t.Errorf("cancel completed request = %v, want finalized", err)
	}
}

func TestAuthRequestIdempotentCompletion(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var dispatchCount int
	mgr.onCompleted = func(ctx Context, r AuthRequest) {
		dispatchCount++
		if r.Status != AuthRequestStatusCompleted || r.Outcome != "confirmed" {
			t.Errorf("dispatched request wrong: status=%q outcome=%q", r.Status, r.Outcome)
		}
	}

	flow.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }

	mgr.Tick(nil)
	mgr.Tick(nil)
	mgr.Tick(nil)

	if dispatchCount != 1 {
		t.Fatalf("completion dispatched %d times, want exactly once", dispatchCount)
	}

	got, err := mgr.Get(nil, req.ID, token)
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if got.Status != AuthRequestStatusCompleted || got.Outcome != "confirmed" || got.CompletedAt == nil {
		t.Errorf("final state wrong: %+v", got)
	}
}

func TestAuthRequestUnknownOutcomeStaysPending(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var dispatchCount int
	mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatchCount++ }

	flow.pollFn = func(ctx Context, id string) (string, error) { return "some-plugin-private-outcome", nil }

	mgr.Tick(nil)

	if dispatchCount != 0 {
		t.Fatal("unknown outcome must not complete the request")
	}
	got, err := mgr.Get(nil, req.ID, token)
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if got.Status != AuthRequestStatusPending {
		t.Errorf("status = %q, want pending (unknown outcomes mean still pending)", got.Status)
	}
	if got.Outcome != "" {
		t.Errorf("pending request must not carry an outcome, got %q", got.Outcome)
	}
}

func TestAuthRequestPollFailuresExpireRequest(t *testing.T) {
	ResetAuthFlows()
	t.Cleanup(ResetAuthFlows)

	flow := &fakeFlow{flowType: "unreachable-flow", terminal: []string{"confirmed"}}
	RegisterAuthFlow(flow.flowType, flow)

	mgr := NewAuthRequestManager(NewMemoryAuthRequestStore(), AuthRequestConfig{PollFailureThreshold: 2}, nil)

	req, token, err := mgr.Create(nil, "unreachable-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	flow.pollFn = func(ctx Context, id string) (string, error) { return "", errors.New("source unreachable") }

	mgr.Tick(nil) // failure 1: still pending
	got, _ := mgr.Get(nil, req.ID, token)
	if got.Status != AuthRequestStatusPending {
		t.Fatalf("status after 1 failure = %q, want pending", got.Status)
	}

	mgr.Tick(nil) // failure 2: threshold reached -> expired (fail closed)
	got, _ = mgr.Get(nil, req.ID, token)
	if got.Status != AuthRequestStatusExpired {
		t.Fatalf("status after repeated failures = %q, want expired", got.Status)
	}
}

func TestAuthRequestScopeDenial(t *testing.T) {
	mgr, _, _ := newTestManager(t)

	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	if _, err := mgr.Get(nil, req.ID, ""); !errors.Is(err, ErrAuthRequestScopeDenied) {
		t.Errorf("get without token = %v, want scope denied", err)
	}
	if _, err := mgr.Get(nil, req.ID, "attacker-token"); !errors.Is(err, ErrAuthRequestScopeDenied) {
		t.Errorf("get with foreign token = %v, want scope denied", err)
	}
	// Existence is not disclosed before the token check: unknown IDs and
	// foreign tokens produce the same error.
	if _, err := mgr.Get(nil, "missing-id", token); !errors.Is(err, ErrAuthRequestScopeDenied) {
		t.Errorf("get missing id = %v, want scope denied", err)
	}
	if err := mgr.Cancel(nil, "missing-id", token); !errors.Is(err, ErrAuthRequestScopeDenied) {
		t.Errorf("cancel missing id = %v, want scope denied", err)
	}

	// Scoped caller succeeds.
	if _, err := mgr.Get(nil, req.ID, token); err != nil {
		t.Errorf("scoped get failed: %v", err)
	}
}

func TestAuthRequestAwaitingConfirmation(t *testing.T) {
	mgr, _, _ := newTestManager(t)

	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	if err := mgr.MarkAwaitingConfirmation(nil, req.ID, "wrong"); !errors.Is(err, ErrAuthRequestScopeDenied) {
		t.Errorf("mark with wrong token = %v, want scope denied", err)
	}
	if err := mgr.MarkAwaitingConfirmation(nil, req.ID, token); err != nil {
		t.Fatalf("mark awaiting failed: %v", err)
	}
	// Idempotent.
	if err := mgr.MarkAwaitingConfirmation(nil, req.ID, token); err != nil {
		t.Errorf("re-mark should be idempotent, got %v", err)
	}

	got, _ := mgr.Get(nil, req.ID, token)
	if got.Status != AuthRequestStatusAwaitingConfirmation {
		t.Errorf("status = %q, want awaiting_confirmation", got.Status)
	}
}

func TestAuthRequestStatusHelpers(t *testing.T) {
	if !AuthRequestStatusPending.IsActive() || !AuthRequestStatusAwaitingConfirmation.IsActive() {
		t.Error("pending and awaiting_confirmation must be active")
	}
	for _, s := range []AuthRequestStatus{AuthRequestStatusCompleted, AuthRequestStatusExpired, AuthRequestStatusCancelled} {
		if s.IsTerminal() != true || s.IsActive() {
			t.Errorf("%q must be terminal and not active", s)
		}
	}
}

func TestRegisterAuthFlowsFromPlugins(t *testing.T) {
	ResetState()
	defer ResetState()

	RegisterPlugin(PluginInfo{
		ID:      "auth-plugin",
		Version: build.New("test-version", "", "", "", "", "", ""),
		AuthFlows: []AuthFlowRegistration{
			{Type: "", Flow: &fakeFlow{flowType: "ignored"}}, // invalid: empty type
			{Type: "nil-flow", Flow: nil},                    // invalid: nil flow
			{Type: "plugin-flow", Flow: &fakeFlow{flowType: "plugin-flow"}},
		},
	})

	RegisterAuthFlowsFromPlugins()

	if _, ok := GetAuthFlow("plugin-flow"); !ok {
		t.Fatal("valid plugin flow should be registered")
	}
	if _, ok := GetAuthFlow("nil-flow"); ok {
		t.Fatal("nil flow should not be registered")
	}
	if _, ok := GetAuthFlow(""); ok {
		t.Fatal("empty type should not be registered")
	}
}

func TestPluginWithOnlyAuthFlowsIsAccepted(t *testing.T) {
	ResetState()
	defer ResetState()

	// Must not panic: an auth-flow-only plugin is a valid component set.
	RegisterPlugin(PluginInfo{
		ID:        "flow-only-plugin",
		Version:   build.New("test-version", "", "", "", "", "", ""),
		AuthFlows: []AuthFlowRegistration{{Type: "solo", Flow: &fakeFlow{flowType: "solo"}}},
	})
}

func TestRegisterAuthFlow_EmptyTypePanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic for empty flow type")
		}
	}()
	RegisterAuthFlow("", &fakeFlow{})
}

// TestAuthRequestStateMachine pins the declared edges of the auth request
// state machine: pending reaches every other state, awaiting confirmation is
// an optional intermediate, and terminal statuses are sinks.
func TestAuthRequestStateMachine(t *testing.T) {
	all := []AuthRequestStatus{
		AuthRequestStatusPending,
		AuthRequestStatusAwaitingConfirmation,
		AuthRequestStatusCompleted,
		AuthRequestStatusExpired,
		AuthRequestStatusCancelled,
	}

	for _, target := range all[1:] {
		if !canAuthRequestTransition(AuthRequestStatusPending, target) {
			t.Errorf("pending -> %s must be legal", target)
		}
	}
	for _, target := range []AuthRequestStatus{
		AuthRequestStatusCompleted,
		AuthRequestStatusExpired,
		AuthRequestStatusCancelled,
	} {
		if !canAuthRequestTransition(AuthRequestStatusAwaitingConfirmation, target) {
			t.Errorf("awaiting_confirmation -> %s must be legal", target)
		}
	}
	if canAuthRequestTransition(AuthRequestStatusAwaitingConfirmation, AuthRequestStatusAwaitingConfirmation) {
		t.Error("awaiting_confirmation must not reach itself")
	}
	for _, terminal := range []AuthRequestStatus{
		AuthRequestStatusCompleted,
		AuthRequestStatusExpired,
		AuthRequestStatusCancelled,
	} {
		for _, target := range all {
			if canAuthRequestTransition(terminal, target) {
				t.Errorf("%s must be a sink, but %s -> %s is legal", terminal, terminal, target)
			}
		}
	}
}

func TestAuthRequestConfigValidation(t *testing.T) {
	// Zero values are unset-acceptable; the constructor guardrail fills them.
	if err := (AuthRequestConfig{}).Validate(); err != nil {
		t.Errorf("zero config should validate: %v", err)
	}
	cfg := (AuthRequestConfig{}).withDefaults()
	if cfg.TTL <= 0 || cfg.PollInterval <= 0 || cfg.PollFailureThreshold <= 0 || cfg.PollTimeout <= 0 {
		t.Errorf("defaults not applied: %+v", cfg)
	}

	// Explicit values survive the guardrail untouched.
	cfg = (AuthRequestConfig{TTL: time.Minute, PollInterval: time.Second, PollFailureThreshold: 5, PollTimeout: 3 * time.Second}).withDefaults()
	if cfg.TTL != time.Minute || cfg.PollInterval != time.Second || cfg.PollFailureThreshold != 5 || cfg.PollTimeout != 3*time.Second {
		t.Errorf("explicit values overridden: %+v", cfg)
	}

	// Negative values are rejected.
	if err := (AuthRequestConfig{TTL: -time.Minute}).Validate(); err == nil {
		t.Error("negative ttl must be rejected")
	}
	if err := (AuthRequestConfig{PollInterval: -1}).Validate(); err == nil {
		t.Error("negative poll interval must be rejected")
	}
	if err := (AuthRequestConfig{PollFailureThreshold: -1}).Validate(); err == nil {
		t.Error("negative failure threshold must be rejected")
	}
	if err := (AuthRequestConfig{PollTimeout: -1}).Validate(); err == nil {
		t.Error("negative poll timeout must be rejected")
	}

	// Defaults() stays consistent with the guardrail.
	defs := (AuthRequestConfig{}).Defaults()
	if len(defs) != 4 {
		t.Errorf("expected 4 defaults, got %d", len(defs))
	}
	if defs["TTL"] != defaultAuthRequestTTL || defs["PollInterval"] != defaultAuthRequestPollInterval ||
		defs["PollFailureThreshold"] != defaultAuthRequestPollFailureThreshold ||
		defs["PollTimeout"] != defaultAuthRequestPollTimeout {
		t.Errorf("Defaults() drifted from guardrail defaults: %v", defs)
	}
}

func TestMemoryAuthRequestStoreIsolation(t *testing.T) {
	store := NewMemoryAuthRequestStore()
	req := AuthRequest{
		ID:           "id-1",
		Status:       AuthRequestStatusPending,
		Presentation: json.RawMessage(`{"a":1}`),
		CompletedAt:  nil,
	}
	if err := store.Create(nil, req); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if err := store.Create(nil, req); !errors.Is(err, ErrAuthRequestAlreadyExists) {
		t.Errorf("duplicate create = %v, want already exists", err)
	}

	got, ok := store.Get(nil, "id-1")
	if !ok {
		t.Fatal("get failed")
	}
	// Mutating the returned copy must not affect the store.
	got.Presentation[0] = 'x'
	again, _ := store.Get(nil, "id-1")
	if string(again.Presentation) != `{"a":1}` {
		t.Fatal("store must not alias caller state")
	}

	if err := store.Update(nil, AuthRequest{ID: "missing"}); !errors.Is(err, ErrAuthRequestNotFound) {
		t.Errorf("update missing = %v, want not found", err)
	}
}

func TestAuthRequestStartStopLifecycle(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var mu sync.Mutex
	var dispatched int
	mgr.onCompleted = func(ctx Context, r AuthRequest) {
		mu.Lock()
		dispatched++
		mu.Unlock()
	}
	flow.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }

	// Stop before Start is a no-op; double Start is a no-op.
	mgr.Stop()

	ctx := newLoopContext()
	mgr.Start(ctx)
	mgr.Start(ctx) // must not spawn a second loop
	mgr.Stop()
	mgr.Stop() // idempotent

	// Drive one deterministic cycle after the loop stopped; completion still
	// dispatches exactly once even if a stray tick raced.
	mgr.Tick(nil)
	mgr.Tick(nil)

	mu.Lock()
	got := dispatched
	mu.Unlock()
	if got != 1 {
		t.Fatalf("dispatched %d times, want exactly once", got)
	}
	if _, err := mgr.Get(nil, req.ID, token); err != nil {
		t.Fatalf("get failed: %v", err)
	}
}

// TestAuthRequestCreateRejectsUnencodableIdentity pins fail-closed creation:
// an unencodable assertedIdentity option must error out without invoking the
// flow or storing anything, so no plugin-side state is orphaned.
func TestAuthRequestCreateRejectsUnencodableIdentity(t *testing.T) {
	mgr, store, flow := newTestManager(t)

	var createCalls int
	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		createCalls++
		return nil, time.Now().Add(time.Hour), nil
	}

	_, _, err := mgr.Create(nil, "test-flow", map[string]any{AuthOptAssertedIdentity: make(chan int)})
	if !errors.Is(err, ErrAuthRequestOptionUnencodable) {
		t.Fatalf("unencodable identity must fail closed with sentinel, got %v", err)
	}

	// Malformed raw bytes are rejected the same way as unencodable values.
	_, _, err = mgr.Create(nil, "test-flow", map[string]any{AuthOptAssertedIdentity: json.RawMessage(`{"sub":`)})
	if !errors.Is(err, ErrAuthRequestOptionUnencodable) {
		t.Fatalf("malformed raw identity must fail closed with sentinel, got %v", err)
	}

	if createCalls != 0 {
		t.Errorf("flow.Create invoked %d times for rejected creations, want zero", createCalls)
	}
	active, _ := store.ListActive(nil)
	if len(active) != 0 {
		t.Errorf("request stored despite invalid identity: %d active", len(active))
	}
}

// TestAuthRequestPollTimeoutFailsClosed pins that a hung plugin poll is
// treated as an unreachable completion source: each timed-out tick counts as
// a failure and the request expires at the threshold, with no dispatch.
func TestAuthRequestPollTimeoutFailsClosed(t *testing.T) {
	mgr, store, flow := newTestManager(t)
	mgr.cfg.PollTimeout = 20 * time.Millisecond

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, _, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var dispatched int
	mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatched++ }
	flow.pollFn = func(ctx Context, id string) (string, error) {
		time.Sleep(200 * time.Millisecond) // outlives the poll timeout
		return "confirmed", nil
	}

	// Threshold is 3: three timed-out polls expire the request fail closed.
	for i := 0; i < 3; i++ {
		mgr.Tick(nil)
	}

	got, ok := store.Get(nil, req.ID)
	if !ok {
		t.Fatal("request disappeared")
	}
	if got.Status != AuthRequestStatusExpired {
		t.Errorf("status = %q, want expired after repeated poll timeouts", got.Status)
	}
	if dispatched != 0 {
		t.Errorf("dispatched %d times, want zero for a timed-out flow", dispatched)
	}
}

// TestAuthRequestExpiryDuringBlockingPoll pins fail-closed expiry across a
// slow plugin call: a request that expires while Poll blocks must end up
// expired, never completed, and never dispatch.
func TestAuthRequestPollCancellationReachesPlugin(t *testing.T) {
	mgr, _, flow := newTestManager(t)
	mgr.cfg.PollTimeout = 50 * time.Millisecond

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	if _, _, err := mgr.Create(nil, "test-flow", nil); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var sawDeadline atomic.Bool
	returned := make(chan error, 1)
	flow.pollFn = func(ctx Context, id string) (string, error) {
		if _, ok := ctx.Deadline(); ok {
			sawDeadline.Store(true)
		}
		<-ctx.Done()
		returned <- ctx.Err()
		return "", ctx.Err()
	}

	lc := newLoopContext()
	mgr.Start(lc)
	mgr.Tick(lc)

	select {
	case err := <-returned:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("poll cancellation error = %v, want deadline exceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("poll worker never observed cancellation; deadline not propagated to flow.Poll")
	}
	if !sawDeadline.Load() {
		t.Error("poll context carried no deadline")
	}
	mgr.Stop()
}

func TestAuthRequestPollPanicFailsClosed(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var dispatched int
	mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatched++ }
	flow.pollFn = func(ctx Context, id string) (string, error) { panic("plugin exploded") }

	for i := 0; i < 3; i++ { // PollFailureThreshold default is 3
		mgr.Tick(nil)
	}

	got, _ := mgr.Get(nil, req.ID, token)
	if got.Status != AuthRequestStatusExpired {
		t.Fatalf("status = %q, want expired after repeated poll panics", got.Status)
	}
	if dispatched != 0 {
		t.Errorf("dispatched %d times, want zero", dispatched)
	}
}

func TestAuthRequestDispatcherPanicDoesNotKillLoop(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var dispatches int
	mgr.onCompleted = func(ctx Context, r AuthRequest) {
		dispatches++
		panic("consumer exploded")
	}
	flow.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }

	mgr.Tick(nil)

	got, _ := mgr.Get(nil, req.ID, token)
	if got.Status != AuthRequestStatusCompleted {
		t.Fatalf("status = %q, want completed despite panicking dispatcher", got.Status)
	}
	if dispatches != 1 {
		t.Errorf("dispatched %d times, want one", dispatches)
	}

	// The second tick must not re-dispatch: exactly-once holds even when
	// the consumer callback failed.
	mgr.Tick(nil)
	if dispatches != 1 {
		t.Errorf("dispatched %d times after second tick, want still one", dispatches)
	}
}

func TestAuthRequestExpiryDuringBlockingPoll(t *testing.T) {
	mgr, store, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	req, _, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	req.ExpiresAt = time.Now().Add(100 * time.Millisecond)
	if err := store.Update(nil, req); err != nil {
		t.Fatalf("update failed: %v", err)
	}

	var dispatched int
	mgr.onCompleted = func(ctx Context, r AuthRequest) { dispatched++ }
	flow.pollFn = func(ctx Context, id string) (string, error) {
		time.Sleep(300 * time.Millisecond) // outlives the request's expiry
		return "confirmed", nil
	}

	mgr.Tick(nil)

	got, ok := store.Get(nil, req.ID)
	if !ok {
		t.Fatal("request disappeared")
	}
	if got.Status != AuthRequestStatusExpired {
		t.Errorf("status = %q, want expired (fail closed across blocking poll)", got.Status)
	}
	if dispatched != 0 {
		t.Errorf("dispatched %d times, want zero for an expired request", dispatched)
	}
}

// TestAuthRequestLifecycleConcurrentChurn hammers Start/Stop from paired
// goroutines. Stop must return as soon as its own generation exits; a shared
// wait would hang here once a concurrent Start spawns a newer loop, and an
// orphaned loop would keep polling after the churn settles.
func TestAuthRequestLifecycleConcurrentChurn(t *testing.T) {
	mgr, _, flow := newTestManager(t)
	mgr.cfg.PollInterval = 10 * time.Millisecond

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	if _, _, err := mgr.Create(nil, "test-flow", nil); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var mu sync.Mutex
	polls := 0
	flow.pollFn = func(ctx Context, id string) (string, error) {
		mu.Lock()
		polls++
		mu.Unlock()
		return "", nil // still pending
	}

	churnDone := make(chan struct{})
	go func() {
		defer close(churnDone)
		for i := 0; i < 100; i++ {
			c := newLoopContext()
			var pair sync.WaitGroup
			pair.Add(2)
			go func() { defer pair.Done(); mgr.Start(c) }()
			go func() { defer pair.Done(); mgr.Stop() }()
			pair.Wait()
		}
	}()

	select {
	case <-churnDone:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent Start/Stop churn deadlocked")
	}

	mgr.Stop() // settle any generation still running
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	before := polls
	mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	after := polls
	mu.Unlock()
	if after != before {
		t.Errorf("orphan loop still polling after lifecycle settled (%d -> %d)", before, after)
	}
}

// TestAuthRequestRetentionEviction pins the retention horizon: finalized
// state stays readable until expiry plus authRequestRetentionGrace, then the
// store and manager bookkeeping are evicted on a later tick.
func TestAuthRequestRetentionEviction(t *testing.T) {
	mgr, store, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	flow.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }

	// Within horizon: finalized state stays readable.
	fresh, freshToken, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	mgr.Tick(nil) // completes; evict-at is expiry+24h, in the future
	if got, err := mgr.Get(nil, fresh.ID, freshToken); err != nil || got.Status != AuthRequestStatusCompleted {
		t.Fatalf("get after completion = (%q, %v), want completed", got.Status, err)
	}

	// Past horizon: finalize a request whose expiry is already far past.
	old, oldToken, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	old.ExpiresAt = time.Now().Add(-48 * time.Hour)
	if err := store.Update(nil, old); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	mgr.Tick(nil) // completes; evict-at already passed

	mgr.Tick(nil) // sweep drops bookkeeping; ListActive evicts the item
	if _, err := mgr.Get(nil, old.ID, oldToken); err == nil {
		t.Error("get past retention must fail")
	}
	if _, ok := store.Get(nil, old.ID); ok {
		t.Error("store must evict finalized request past the retention horizon")
	}
	mgr.mu.Lock()
	_, tokenStill := mgr.tokens[old.ID]
	_, evictionStill := mgr.evictions[old.ID]
	mgr.mu.Unlock()
	if tokenStill || evictionStill {
		t.Error("manager bookkeeping must be dropped past the retention horizon")
	}

	// The within-horizon request is untouched by the sweep.
	if _, err := mgr.Get(nil, fresh.ID, freshToken); err != nil {
		t.Errorf("get within retention = %v, want finalized state", err)
	}

	// Cancellation follows the same retention rule: a cancelled request whose
	// expiry is already past is swept like any other finalized one.
	cancelled, cancelledToken, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	cancelled.ExpiresAt = time.Now().Add(-48 * time.Hour)
	if err := store.Update(nil, cancelled); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if err := mgr.Cancel(nil, cancelled.ID, cancelledToken); err != nil {
		t.Fatalf("cancel failed: %v", err)
	}
	mgr.Tick(nil) // sweep drops bookkeeping; ListActive evicts the item
	if _, err := mgr.Get(nil, cancelled.ID, cancelledToken); err == nil {
		t.Error("get past retention after cancel must fail")
	}
}

// TestAuthRequestLoopRestartAfterContextCancellation pins that a cancelled
// loop context does not leave the manager stuck as running. Stop() is
// deliberately absent between cancellation and restart: it would reset running
// and mask the very bug this test guards against.
func TestAuthRequestLoopRestartAfterContextCancellation(t *testing.T) {
	mgr, _, flow := newTestManager(t)
	mgr.cfg.PollInterval = 10 * time.Millisecond

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(time.Hour), nil
	}
	if _, _, err := mgr.Create(nil, "test-flow", nil); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	var mu sync.Mutex
	polls := 0
	flow.pollFn = func(ctx Context, id string) (string, error) {
		mu.Lock()
		polls++
		mu.Unlock()
		return "", nil // still pending
	}

	ctx1 := newLoopContext()
	mgr.Start(ctx1)
	close(ctx1.done) // context cancellation ends the loop
	time.Sleep(100 * time.Millisecond)

	ctx2 := newLoopContext()
	mgr.Start(ctx2) // must actually restart, not no-op

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := polls
		mu.Unlock()
		if n >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mgr.Stop()
	close(ctx2.done)

	mu.Lock()
	got := polls
	mu.Unlock()
	if got < 1 {
		t.Fatalf("poll loop did not restart after context cancellation (polls=%d)", got)
	}
}

// loopContext is a minimal core.Context for the poll-loop lifecycle test.
// The loop only exercises Done(); Logger is nil-safe by framework contract,
// and the default 2s poll interval never fires inside the short test.
type loopContext struct {
	Context
	done chan struct{}
}

func newLoopContext() *loopContext {
	return &loopContext{done: make(chan struct{})}
}

func (c *loopContext) Done() <-chan struct{} { return c.done }
func (c *loopContext) Logger() *Logger       { return nil }
func (c *loopContext) GetContext() context.Context {
	return context.Background()
}

func TestUnknownOutcomeAfterExpiryNeverCompletes(t *testing.T) {
	mgr, _, flow := newTestManager(t)

	flow.createFn = func(ctx Context, opts map[string]any) (json.RawMessage, time.Time, error) {
		return nil, time.Now().Add(-time.Millisecond), nil
	}
	req, token, err := mgr.Create(nil, "test-flow", nil)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	flow.pollFn = func(ctx Context, id string) (string, error) { return "confirmed", nil }
	mgr.Tick(nil)

	got, _ := mgr.Get(nil, req.ID, token)
	if got.Status != AuthRequestStatusExpired {
		t.Fatalf("status = %q, want expired (expiry precedes polling)", got.Status)
	}
}
