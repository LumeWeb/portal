package core

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"go.uber.org/zap"
)

// CompletionDispatcher is called exactly once per request, when the framework
// transitions it to completed. It receives the finalized request including the
// plugin-owned outcome string. Consumers of this hook decide what verified
// state (if any) may be turned into a session; the framework never issues
// sessions itself and never caches identity or key state.
type CompletionDispatcher func(ctx Context, req AuthRequest)

// AuthRequestManager owns the auth request lifecycle: creation with
// unguessable IDs and capability tokens, scoping of polling/cancellation to
// the creating caller, the framework poll loop that calls flow plugins,
// expiry enforcement, and completion dispatch. It is fail closed: an
// unreachable completion source expires the request rather than leaving it
// half-verified, and terminal statuses are never overwritten.
type AuthRequestManager struct {
	mu          sync.Mutex
	store       AuthRequestStore
	cfg         AuthRequestConfig
	onCompleted CompletionDispatcher

	// tokens, dispatched, and evictions hold entries only while a request is
	// within the retention horizon; sweepEvictions drops them once a finalized
	// request passes expiry plus authRequestRetentionGrace.
	tokens       map[string][]byte    // request ID -> capability token issued at creation
	dispatched   map[string]bool      // exactly-once completion dispatch guard
	evictions    map[string]time.Time // request ID -> when bookkeeping may be dropped
	pollFailures map[string]int       // consecutive poll failures per request

	running    bool
	runCh      chan struct{}
	genDone    chan struct{} // closed when the current generation's goroutine exits
	generation int           // bumped per Start; exit handling only clears state for its own generation
}

// NewAuthRequestManager builds a manager over the given store. A zero cfg has
// its defaults applied. onCompleted may be nil.
func NewAuthRequestManager(store AuthRequestStore, cfg AuthRequestConfig, onCompleted CompletionDispatcher) *AuthRequestManager {
	if store == nil {
		panic("auth request manager requires a store")
	}
	cfg = cfg.withDefaults()
	return &AuthRequestManager{
		store:        store,
		cfg:          cfg,
		onCompleted:  onCompleted,
		tokens:       make(map[string][]byte),
		dispatched:   make(map[string]bool),
		evictions:    make(map[string]time.Time),
		pollFailures: make(map[string]int),
	}
}

// Config returns the effective (default-filled) configuration.
func (m *AuthRequestManager) Config() AuthRequestConfig { return m.cfg }

// Create starts a new auth request of the given flow type. It returns the
// stored request and an unguessable capability token that scopes polling and
// cancellation to this caller. If the flow is not registered or its Create
// fails, no request is created (fail closed). Validation and ID/token
// generation happen before the flow is invoked, so a rejected creation never
// triggers plugin side effects.
func (m *AuthRequestManager) Create(ctx Context, flowType string, opts map[string]any) (AuthRequest, string, error) {
	flow, ok := GetAuthFlow(flowType)
	if !ok {
		return AuthRequest{}, "", fmt.Errorf("%w: %q", ErrAuthFlowNotRegistered, flowType)
	}

	// Local validation and ID/token generation happen before the flow is
	// invoked so a rejected creation never triggers plugin side effects.
	assertedIdentity, err := extractAssertedIdentity(opts)
	if err != nil {
		return AuthRequest{}, "", err
	}
	id, err := newAuthRequestID()
	if err != nil {
		return AuthRequest{}, "", err
	}
	token, err := newCapabilityToken()
	if err != nil {
		return AuthRequest{}, "", err
	}

	// Flows correlate their pending state by the framework-generated request
	// id, so it is injected on a copy of the options: the caller's map is
	// never mutated and any caller-supplied value is overwritten.
	flowOpts := make(map[string]any, len(opts)+1)
	for k, v := range opts {
		flowOpts[k] = v
	}
	flowOpts[AuthOptRequestID] = id

	presentation, expiresAt, err := flow.Create(ctx, flowOpts)
	if err != nil {
		return AuthRequest{}, "", fmt.Errorf("auth flow %q create: %w", flowType, err)
	}
	if expiresAt.IsZero() {
		expiresAt = time.Now().Add(m.cfg.TTL)
	}

	req := AuthRequest{
		ID:               id,
		Type:             flowType,
		Status:           AuthRequestStatusPending,
		CreatedAt:        time.Now(),
		ExpiresAt:        expiresAt,
		AssertedIdentity: assertedIdentity,
		Presentation:     presentation,
	}
	if err := m.store.Create(ctx, req); err != nil {
		// The flow already ran and may hold state keyed by the injected id;
		// nothing will ever poll or expire this request, so give the flow a
		// chance to discard it. Best effort: the store error is what matters.
		m.cleanupPendingRequest(ctx, flowType, id)
		return AuthRequest{}, "", err
	}

	m.mu.Lock()
	m.tokens[id] = []byte(token)
	m.mu.Unlock()

	return req, token, nil
}

// Get reads a request for polling. Callers must present the capability token
// issued at creation. Terminal requests keep returning their finalized state
// so polling stays idempotent, until the retention horizon (expiry plus
// authRequestRetentionGrace) evicts them.
func (m *AuthRequestManager) Get(ctx Context, id string, capabilityToken string) (AuthRequest, error) {
	// Scope is verified before the store lookup so an unscoped caller cannot
	// learn whether a request ID exists.
	if !m.scopeOK(id, capabilityToken) {
		return AuthRequest{}, ErrAuthRequestScopeDenied
	}
	req, ok := m.store.Get(ctx, id)
	if !ok {
		return AuthRequest{}, ErrAuthRequestNotFound
	}
	return req, nil
}

// Cancel terminates an active request. It is scoped like Get. Cancelling an
// already-cancelled request is a no-op; cancelling a completed or expired
// request fails with ErrAuthRequestFinalized (terminal statuses are never
// rewritten).
func (m *AuthRequestManager) Cancel(ctx Context, id string, capabilityToken string) error {
	// Scope is verified before the store lookup so an unscoped caller cannot
	// learn whether a request ID exists.
	if !m.scopeOK(id, capabilityToken) {
		return ErrAuthRequestScopeDenied
	}

	m.mu.Lock()
	req, ok := m.store.Get(ctx, id)
	if !ok {
		m.mu.Unlock()
		return ErrAuthRequestNotFound
	}
	if req.Status == AuthRequestStatusCancelled {
		m.mu.Unlock()
		return nil // idempotent
	}
	if !canAuthRequestTransition(req.Status, AuthRequestStatusCancelled) {
		m.mu.Unlock()
		return fmt.Errorf("%w: status %q", ErrAuthRequestFinalized, req.Status)
	}
	flowType := req.Type
	err := m.finalizeLocked(ctx, &req, AuthRequestStatusCancelled)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	// Cancelled without the flow's involvement: same release path as expiry.
	m.cleanupPendingRequest(ctx, flowType, id)
	return nil
}

// MarkAwaitingConfirmation moves a pending request to the optional
// awaiting-confirmation intermediate state. Scoped like Get. Idempotent when
// already awaiting; fails on terminal statuses.
func (m *AuthRequestManager) MarkAwaitingConfirmation(ctx Context, id string, capabilityToken string) error {
	if !m.scopeOK(id, capabilityToken) {
		return ErrAuthRequestScopeDenied
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	req, ok := m.store.Get(ctx, id)
	if !ok {
		return ErrAuthRequestNotFound
	}
	if req.Status == AuthRequestStatusAwaitingConfirmation {
		return nil // idempotent
	}
	if !canAuthRequestTransition(req.Status, AuthRequestStatusAwaitingConfirmation) {
		return fmt.Errorf("%w: status %q", ErrAuthRequestFinalized, req.Status)
	}

	req.Status = AuthRequestStatusAwaitingConfirmation
	return m.store.Update(ctx, req)
}

// Tick runs one framework cycle: an expiry sweep followed by polling every
// active request through its flow. It is exported so tests and embedders can
// drive the loop deterministically; Start runs it on a ticker instead.
func (m *AuthRequestManager) Tick(ctx Context) {
	m.sweepEvictions()

	active, err := m.store.ListActive(ctx)
	if err != nil {
		m.logWarn(ctx, "auth request: list active failed", err)
		return
	}

	for _, req := range active {
		// Expiry is enforced before polling with a fresh timestamp, and
		// complete() re-checks wall-clock expiry, so a request that expires
		// during a blocking poll can never complete afterwards.
		now := time.Now()
		if !now.Before(req.ExpiresAt) {
			m.expire(ctx, req.ID)
			continue
		}

		flow, ok := GetAuthFlow(req.Type)
		if !ok {
			m.recordPollFailure(ctx, req.ID, fmt.Errorf("%w: %q", ErrAuthFlowNotRegistered, req.Type))
			continue
		}

		outcome, err := m.pollWithTimeout(ctx, flow, req.ID)
		if err != nil {
			// Completion source unreachable: fail closed via repeated failures.
			m.recordPollFailure(ctx, req.ID, err)
			continue
		}

		if outcome == "" {
			// Poll reached the source and nothing is terminal yet: prior
			// failures do not count toward expiry.
			m.resetFailures(req.ID)
			continue // still pending
		}
		if m.isTerminalOutcome(flow, outcome) {
			// Verified state is fetched before completing so a flow that cannot
			// produce it fails closed like an unreachable completion source.
			payload, err := completionPayloadOf(ctx, flow, req.ID, m.cfg.PollTimeout)
			if err != nil {
				m.recordPollFailure(ctx, req.ID, err)
				continue
			}
			m.complete(ctx, req.ID, outcome, payload)
			continue
		}
		// Unknown outcome: means "still pending", never an error.
		m.resetFailures(req.ID)
		m.logDebug(ctx, "auth request: unknown outcome treated as pending",
			map[string]any{"id": req.ID, "type": req.Type})
	}
}

// pollWithTimeout bounds a single plugin call so one hung flow cannot stall
// the loop indefinitely; a timeout is reported as an unreachable completion
// source and feeds the fail-closed failure path.
func (m *AuthRequestManager) pollWithTimeout(ctx Context, flow AuthFlow, id string) (string, error) {
	return callFlowBounded(ctx, m.cfg.PollTimeout, "poll", id, func(c Context) (string, error) {
		return flow.Poll(c, id)
	})
}

// callFlowBounded runs plugin code under a deadline and recovers panics, so a
// hung or exploding implementation neither stalls the caller nor takes down
// the process. The derived standard context carries the deadline through the
// core.Context interface when the caller built one, letting a cooperative
// plugin abort its own work instead of leaking the worker goroutine until it
// returns on its own. A nil context passes through unchanged with timer-only
// bounding. The worker sends into a buffered channel, so it never blocks even
// if the plugin returns long after the deadline. Timeout is reported from a
// single source rather than racing two timers.
func callFlowBounded[T any](ctx Context, timeout time.Duration, what string, id string, call func(ctx Context) (T, error)) (T, error) {
	var zero T
	callCtx := ctx
	var stdCtx context.Context
	if ctx != nil {
		var cancel context.CancelFunc
		stdCtx, cancel = context.WithTimeout(ctx.GetContext(), timeout)
		defer cancel()
		callCtx = timedContext{Context: ctx, std: stdCtx}
	}

	type result struct {
		val T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		// A panicking plugin fails this call like an unreachable source
		// instead of taking down the process from an unrecovered worker.
		defer func() {
			if r := recover(); r != nil {
				ch <- result{zero, fmt.Errorf("auth flow panicked during %s of request %q: %v\n%s", what, id, r, debug.Stack())}
			}
		}()
		val, err := call(callCtx)
		ch <- result{val, err}
	}()

	if stdCtx != nil {
		// The derived context is the single deadline source: plugin and
		// manager observe the same cancellation event, so a timed-out call
		// reports DeadlineExceeded rather than racing two timers.
		select {
		case r := <-ch:
			return r.val, r.err
		case <-stdCtx.Done():
			return zero, fmt.Errorf("%s of request %q timed out after %s", what, id, timeout)
		}
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.val, r.err
	case <-timer.C:
		return zero, fmt.Errorf("%s of request %q timed out after %s", what, id, timeout)
	}
}

// timedContext presents a derived standard context through the core.Context
// interface. Methods outside the standard context surface delegate to the
// original context unchanged.
type timedContext struct {
	Context
	std context.Context
}

func (c timedContext) GetContext() context.Context { return c.std }
func (c timedContext) Done() <-chan struct{}       { return c.std.Done() }
func (c timedContext) Deadline() (time.Time, bool) { return c.std.Deadline() }
func (c timedContext) Err() error                  { return c.std.Err() }
func (c timedContext) Value(key any) any           { return c.std.Value(key) }

// sweepEvictions drops bookkeeping for finalized requests whose retention
// horizon has passed. The store evicts the request objects themselves during
// the same tick's ListActive scan.
func (m *AuthRequestManager) sweepEvictions() {
	now := time.Now()
	m.mu.Lock()
	for id, evictAt := range m.evictions {
		if now.After(evictAt) {
			delete(m.tokens, id)
			delete(m.dispatched, id)
			delete(m.pollFailures, id)
			delete(m.evictions, id)
		}
	}
	m.mu.Unlock()
}

// Start runs the poll loop on a ticker until Stop is called or ctx is done.
// Starting an already-running manager is a no-op. When the loop exits because
// ctx is done, the manager stops cleanly and can be started again. Stop waits
// only for the generation it stops, so a concurrent Start cannot extend it.
func (m *AuthRequestManager) Start(ctx Context) {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return
	}
	m.running = true
	m.generation++
	gen := m.generation
	ch := make(chan struct{})
	done := make(chan struct{})
	m.runCh = ch
	m.genDone = done
	m.mu.Unlock()

	go func() {
		defer func() {
			m.mu.Lock()
			if m.generation == gen {
				m.running = false
			}
			m.mu.Unlock()
			close(done)
		}()
		ticker := time.NewTicker(m.cfg.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				return
			case <-ticker.C:
				m.Tick(ctx)
			}
		}
	}()
}

// Stop halts the poll loop and waits for that generation to exit. Safe to call
// when not running or multiple times; a concurrent Start spawns an independent
// loop instead of extending this wait.
func (m *AuthRequestManager) Stop() {
	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return
	}
	m.running = false
	ch := m.runCh
	done := m.genDone
	m.mu.Unlock()

	close(ch)
	<-done
}

// complete transitions an active request to completed and dispatches exactly
// once. Concurrent or repeated ticks never re-dispatch.
func (m *AuthRequestManager) complete(ctx Context, id string, outcome string, payload json.RawMessage) {
	m.mu.Lock()
	if m.dispatched[id] {
		m.mu.Unlock()
		return
	}
	req, ok := m.store.Get(ctx, id)
	if !ok || !req.Status.IsActive() {
		m.mu.Unlock()
		return
	}

	// Poll can block past the request's expiry; fail closed by expiring
	// instead of completing once wall clock has passed ExpiresAt.
	if !time.Now().Before(req.ExpiresAt) {
		flowType := req.Type
		err := m.finalizeLocked(ctx, &req, AuthRequestStatusExpired)
		m.mu.Unlock()
		if err != nil {
			m.logWarn(ctx, "auth request: expire store update failed", err)
			return
		}
		m.cleanupPendingRequest(ctx, flowType, id)
		return
	}

	now := time.Now()
	req.Outcome = outcome
	req.CompletedAt = &now
	if len(payload) > 0 {
		req.AssertedIdentity = payload
	}
	if err := m.finalizeLocked(ctx, &req, AuthRequestStatusCompleted); err != nil {
		m.logWarn(ctx, "auth request: complete store update failed", err)
		m.mu.Unlock()
		return
	}
	m.dispatched[id] = true
	m.mu.Unlock()

	if m.onCompleted != nil {
		// A panicking consumer fails this dispatch instead of killing the
		// goroutine running Tick; the request stays completed and the loop
		// keeps serving other requests.
		func() {
			defer func() {
				if r := recover(); r != nil {
					m.logWarn(ctx, "auth request: completion dispatcher panicked",
						fmt.Errorf("%v\n%s", r, debug.Stack()))
				}
			}()
			m.onCompleted(ctx, req)
		}()
	}
}

// completionPayloadOf asks an AuthFlowCompletionPayloader flow for the verified
// state to attach at completion, bounded like every other plugin call so a hung
// implementation cannot stall the poll loop. Flows without the interface get nil
// and no error. A panicking implementation fails the completion like a poll
// error instead of taking down the goroutine running Tick.
func completionPayloadOf(ctx Context, flow AuthFlow, id string, timeout time.Duration) (json.RawMessage, error) {
	payloader, ok := flow.(AuthFlowCompletionPayloader)
	if !ok {
		return nil, nil
	}
	return callFlowBounded(ctx, timeout, "completion payload", id, func(c Context) (json.RawMessage, error) {
		return payloader.CompletionPayload(c, id)
	})
}

// cleanupPendingRequest best-effort discards plugin-side state for a request the
// framework ended without the flow's involvement (persist failure, expiry, or
// cancellation). It is bounded like every other plugin call so a hung
// implementation cannot stall the manager, callers invoke it outside m.mu, and
// its outcome only reaches the log: it never changes what the framework returns.
func (m *AuthRequestManager) cleanupPendingRequest(ctx Context, flowType string, id string) {
	flow, ok := GetAuthFlow(flowType)
	if !ok {
		return
	}
	cleaner, ok := flow.(AuthFlowRequestCleanup)
	if !ok {
		return
	}
	if _, err := callFlowBounded(ctx, m.cfg.PollTimeout, "request cleanup", id, func(c Context) (struct{}, error) {
		return struct{}{}, cleaner.CleanupRequest(c, id)
	}); err != nil {
		m.logWarn(ctx, "auth request: pending state cleanup failed", err)
	}
}

// expire marks an active request expired. No completion dispatch happens: an
// expired request is unverified state and must never yield a session.
func (m *AuthRequestManager) expire(ctx Context, id string) {
	m.mu.Lock()
	req, ok := m.store.Get(ctx, id)
	if !ok || !req.Status.IsActive() {
		m.mu.Unlock()
		return
	}
	flowType := req.Type
	err := m.finalizeLocked(ctx, &req, AuthRequestStatusExpired)
	m.mu.Unlock()
	if err != nil {
		m.logWarn(ctx, "auth request: expire store update failed", err)
		return
	}
	// Expiry ends the request without the flow's involvement: give it the
	// chance to discard state keyed by the id. Bounded and deliberately
	// outside m.mu so a hung cleanup cannot stall the manager.
	m.cleanupPendingRequest(ctx, flowType, id)
}

// finalizeLocked writes req's terminal status to the store and moves its
// bookkeeping into the retention horizon in one place: eviction is registered
// and per-request failure state is dropped here, so no transition path can
// forget them. req is updated in place so the caller sees the finalized state
// (complete dispatches it). The caller must hold m.mu; store errors are
// returned for the caller to log.
func (m *AuthRequestManager) finalizeLocked(ctx Context, req *AuthRequest, status AuthRequestStatus) error {
	req.Status = status
	if err := m.store.Update(ctx, *req); err != nil {
		return err
	}
	m.evictions[req.ID] = req.ExpiresAt.Add(authRequestRetentionGrace)
	delete(m.pollFailures, req.ID)
	return nil
}

func (m *AuthRequestManager) recordPollFailure(ctx Context, id string, err error) {
	m.mu.Lock()
	m.pollFailures[id]++
	n := m.pollFailures[id]
	threshold := m.cfg.PollFailureThreshold
	m.mu.Unlock()

	if n >= threshold {
		m.logWarn(ctx, "auth request: completion source unreachable, expiring request", err)
		m.expire(ctx, id)
		return
	}
	m.logDebug(ctx, "auth request: poll failed", map[string]any{"id": id, "failures": n})
}

func (m *AuthRequestManager) resetFailures(id string) {
	m.mu.Lock()
	delete(m.pollFailures, id)
	m.mu.Unlock()
}

func (m *AuthRequestManager) scopeOK(id string, capabilityToken string) bool {
	m.mu.Lock()
	want := m.tokens[id]
	m.mu.Unlock()
	if len(want) == 0 {
		return false
	}
	got := []byte(capabilityToken)
	return subtle.ConstantTimeCompare(want, got) == 1
}

func (m *AuthRequestManager) isTerminalOutcome(flow AuthFlow, outcome string) bool {
	for _, t := range flow.TerminalOutcomes() {
		if t == outcome {
			return true
		}
	}
	return false
}

// logWarn/logDebug are nil-safe: a missing logger or context must never turn
// framework bookkeeping into a panic.
func (m *AuthRequestManager) logWarn(ctx Context, msg string, err error) {
	if ctx == nil || ctx.Logger() == nil {
		return
	}
	ctx.Logger().Warn(msg, zap.Error(err))
}

func (m *AuthRequestManager) logDebug(ctx Context, msg string, fields map[string]any) {
	if ctx == nil || ctx.Logger() == nil {
		return
	}
	zf := make([]zap.Field, 0, len(fields))
	for k, v := range fields {
		zf = append(zf, zap.Any(k, v))
	}
	ctx.Logger().Debug(msg, zf...)
}
