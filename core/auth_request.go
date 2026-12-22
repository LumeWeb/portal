package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/looplab/fsm"
)

// Auth request lifecycle.
//
// An auth request models a sign-in flow that completes out of band: a client
// creates a request of some flow type, receives a presentation and a
// capability token scoped to the creating caller, then polls for progress
// while confirmation happens outside the requesting session. Completion is
// not a public endpoint; the framework poll loop finds it by calling the
// registered AuthFlow plugin and observing a terminal outcome.
//
// Core owns the resource shape, status machine, flow registry, store
// contract, poll loop, and expiry enforcement. Plugins contribute flows via
// PluginInfo.AuthFlows and own their outcome strings; core treats an outcome
// outside the plugin's declared terminal set as still pending.

// authRequestRetentionGrace is how long a finalized request stays readable
// after its expiry before the framework evicts it. Eventual eviction bounds
// store memory and manager bookkeeping; the horizon is wide enough that any
// realistic client polling window finishes well inside it.
const authRequestRetentionGrace = 24 * time.Hour

// AuthRequestStatus describes where an auth request is in its lifecycle.
type AuthRequestStatus string

const (
	// AuthRequestStatusPending means the request was created and the flow has
	// not yet reported any progress.
	AuthRequestStatusPending AuthRequestStatus = "pending"
	// AuthRequestStatusAwaitingConfirmation is an optional intermediate state
	// a flow may mark while it waits for out-of-band confirmation.
	AuthRequestStatusAwaitingConfirmation AuthRequestStatus = "awaiting_confirmation"
	// AuthRequestStatusCompleted means the flow reported a terminal outcome.
	// A completed request carries the plugin-owned Outcome string.
	AuthRequestStatusCompleted AuthRequestStatus = "completed"
	// AuthRequestStatusExpired means the request passed its ExpiresAt, or its
	// completion source became unreachable beyond the configured failure
	// threshold (fail closed).
	AuthRequestStatusExpired AuthRequestStatus = "expired"
	// AuthRequestStatusCancelled means the creating caller cancelled it.
	AuthRequestStatusCancelled AuthRequestStatus = "cancelled"
)

// IsActive reports whether the request is still being polled and can
// transition to another status. Terminal statuses are never overwritten.
func (s AuthRequestStatus) IsActive() bool {
	return s == AuthRequestStatusPending || s == AuthRequestStatusAwaitingConfirmation
}

// IsTerminal reports whether the request lifecycle has ended.
func (s AuthRequestStatus) IsTerminal() bool {
	return !s.IsActive()
}

// authRequestStateToEvent maps each target status to the FSM event that
// triggers it, following the portal's declarative FSM pattern (cron job
// states, indexd renter objects).
var authRequestStateToEvent = map[AuthRequestStatus]string{
	AuthRequestStatusAwaitingConfirmation: "await_confirmation",
	AuthRequestStatusCompleted:            "complete",
	AuthRequestStatusExpired:              "expire",
	AuthRequestStatusCancelled:            "cancel",
}

// authRequestStateTransitions defines the valid source statuses for each
// destination. Terminal statuses are sinks: no event leaves them, so a
// finalized request can never be rewritten.
var authRequestStateTransitions = map[AuthRequestStatus][]string{
	AuthRequestStatusAwaitingConfirmation: {string(AuthRequestStatusPending)},
	AuthRequestStatusCompleted: {
		string(AuthRequestStatusPending),
		string(AuthRequestStatusAwaitingConfirmation),
	},
	AuthRequestStatusExpired: {
		string(AuthRequestStatusPending),
		string(AuthRequestStatusAwaitingConfirmation),
	},
	AuthRequestStatusCancelled: {
		string(AuthRequestStatusPending),
		string(AuthRequestStatusAwaitingConfirmation),
	},
}

// createAuthRequestFSMEvents builds the FSM event descriptors from the
// declarative state maps.
func createAuthRequestFSMEvents() fsm.Events {
	events := make(fsm.Events, 0, len(authRequestStateToEvent))
	for state, event := range authRequestStateToEvent {
		src, ok := authRequestStateTransitions[state]
		if !ok {
			continue
		}
		events = append(events, fsm.EventDesc{
			Name: event,
			Src:  src,
			Dst:  string(state),
		})
	}
	return events
}

// newAuthRequestFSM creates a looplab FSM seeded with the given status. Every
// transition builds one from the persisted status, so the store stays the
// single source of truth and no in-memory machine can drift from it.
func newAuthRequestFSM(current AuthRequestStatus) *fsm.FSM {
	return fsm.NewFSM(string(current), createAuthRequestFSMEvents(), fsm.Callbacks{})
}

// canAuthRequestTransition reports whether current -> target is a legal edge
// of the auth request state machine.
func canAuthRequestTransition(current, target AuthRequestStatus) bool {
	event, ok := authRequestStateToEvent[target]
	if !ok {
		return false
	}
	return newAuthRequestFSM(current).Can(event)
}

// AuthRequest is the auth request resource.
//
// Outcome strings are typed strings owned by the flow plugin that created the
// request; core interprets them only through the flow's declared terminal
// outcomes. An outcome core does not recognize means "still pending", never an
// error. Identity and key state are carried as opaque data and are never
// cached by the framework.
type AuthRequest struct {
	ID               string            `json:"id"`
	Type             string            `json:"type"`
	Status           AuthRequestStatus `json:"status"`
	CreatedAt        time.Time         `json:"createdAt"`
	ExpiresAt        time.Time         `json:"expiresAt"`
	AssertedIdentity json.RawMessage   `json:"assertedIdentity,omitempty"`
	Presentation     json.RawMessage   `json:"presentation,omitempty"`
	Outcome          string            `json:"outcome,omitempty"`
	CompletedAt      *time.Time        `json:"completedAt,omitempty"`
}

// clone returns a deep copy so stores and callers cannot alias mutable state.
func (r AuthRequest) clone() AuthRequest {
	out := r
	if r.AssertedIdentity != nil {
		out.AssertedIdentity = append(json.RawMessage(nil), r.AssertedIdentity...)
	}
	if r.Presentation != nil {
		out.Presentation = append(json.RawMessage(nil), r.Presentation...)
	}
	if r.CompletedAt != nil {
		t := *r.CompletedAt
		out.CompletedAt = &t
	}
	return out
}

// AuthOptAssertedIdentity is the reserved options key a flow consumer may pass
// to Create to record the identity asserted at request time (e.g. the account
// or key the signer claims to be). It is stored verbatim on the request and is
// never interpreted by core.
const AuthOptAssertedIdentity = "assertedIdentity"

// AuthOptRequestID is the reserved options key the manager sets before invoking
// a flow's Create. Flows read it from opts to correlate the request with their
// own pending state (e.g. a per-request ephemeral key). Manager-authoritative:
// any caller-supplied value is overwritten. Core never interprets it beyond
// injection.
const AuthOptRequestID = "requestID"

// AuthFlow is implemented by plugins that contribute an out-of-band sign-in
// flow. Flows are registered via PluginInfo.AuthFlows; core looks them up by
// type string. All methods receive a core.Context for access to config, DB,
// logger, and registered services.
//
// Contracts:
//   - Create must not issue or assert anything verified; it only prepares the
//     out-of-band presentation. Returning an error means no request is created
//     (fail closed).
//   - Poll must be side-effect free with respect to the request resource and
//     must never report completion unless the underlying confirmation source
//     verified it. An unreachable or failing source should return an error;
//     the framework expires the request after repeated failures.
//   - Outcomes not listed by TerminalOutcomes are treated as "still pending"
//     by the framework, never as errors and never as completion.
type AuthFlow interface {
	// Type returns the unique flow type identifier, e.g. "device-code".
	Type() string

	// Create prepares a new request of this type from the creation options.
	// It returns the presentation the creating client should display or
	// follow, and the time the request expires. A zero expiresAt means the
	// framework default TTL applies.
	Create(ctx Context, opts map[string]any) (presentation json.RawMessage, expiresAt time.Time, err error)

	// Poll asks the flow whether the request has progressed. An empty outcome
	// means still pending. An error means the completion source is currently
	// unreachable; repeated errors expire the request (fail closed). The poll
	// loop polls requests sequentially and bounds each call with
	// AuthRequestConfig.PollTimeout, so a hung implementation is treated as
	// unreachable once its deadline passes.
	Poll(ctx Context, id string) (outcome string, err error)

	// TerminalOutcomes lists the outcome strings this flow considers
	// terminal (request completed). The framework only completes a request
	// when Poll returns one of these.
	TerminalOutcomes() []string
}

// AuthFlowCompletionPayloader is an optional interface a flow may implement to
// deliver the verified state produced at completion. When Poll returns a declared
// terminal outcome, the manager calls CompletionPayload once and stores the result
// as the request's AssertedIdentity before finalizing and dispatching. Core never
// interprets the payload; consumers decode it. Fail closed: an error (or panic)
// fails the completion instead of producing a half-verified session.
type AuthFlowCompletionPayloader interface {
	CompletionPayload(ctx Context, id string) (json.RawMessage, error)
}

// AuthFlowRequestCleanup is an optional interface a stateful flow may implement
// to discard per-request state when the framework ends the request without the
// flow's involvement: persistence failure after Create, expiry, or cancellation.
// Completion never invokes it: the flow returned the terminal outcome itself and
// can discard its own state at that point. Without this hook, plugin-side state
// keyed by the injected requestID would leak on abandoned attempts, because no
// poll or completion ever runs for those ids again. Cleanup is best effort and
// bounded: its outcome never changes what the framework returns.
type AuthFlowRequestCleanup interface {
	CleanupRequest(ctx Context, id string) error
}

var (
	authFlowRegistry   = make(map[string]AuthFlow)
	authFlowRegistryMu sync.RWMutex
)

// Errors returned by the auth request framework.
var (
	// ErrAuthFlowNotRegistered means no plugin declared a flow for the type.
	ErrAuthFlowNotRegistered = errors.New("auth flow not registered")
	// ErrAuthRequestNotFound means no request exists with that ID.
	ErrAuthRequestNotFound = errors.New("auth request not found")
	// ErrAuthRequestScopeDenied means the caller is not scoped to the request
	// (wrong or missing capability token issued at creation).
	ErrAuthRequestScopeDenied = errors.New("auth request scope denied")
	// ErrAuthRequestFinalized means the request already reached a terminal
	// status that cannot be changed by this operation.
	ErrAuthRequestFinalized = errors.New("auth request is finalized")
	// ErrAuthRequestOptionUnencodable means a creation option could not be
	// encoded as JSON; the request is never stored.
	ErrAuthRequestOptionUnencodable = errors.New("auth request option cannot be encoded")
)

// RegisterAuthFlow registers a flow for a type. Called during boot from
// RegisterAuthFlowsFromPlugins(). Nil flows are silently skipped. An empty
// type is rejected with a panic to enforce the type as a required registry key.
func RegisterAuthFlow(flowType string, flow AuthFlow) {
	if flowType == "" {
		panic("auth flow type must not be empty")
	}
	if flow == nil {
		return
	}
	authFlowRegistryMu.Lock()
	defer authFlowRegistryMu.Unlock()
	authFlowRegistry[flowType] = flow
}

// ResetAuthFlows clears the auth flow registry. Called from ResetState to
// ensure test isolation.
func ResetAuthFlows() {
	authFlowRegistryMu.Lock()
	defer authFlowRegistryMu.Unlock()
	authFlowRegistry = make(map[string]AuthFlow)
}

// ListAuthFlowTypes returns the registered flow types, sorted for deterministic output.
func ListAuthFlowTypes() []string {
	authFlowRegistryMu.RLock()
	defer authFlowRegistryMu.RUnlock()

	types := make([]string, 0, len(authFlowRegistry))
	for t := range authFlowRegistry {
		types = append(types, t)
	}
	sort.Strings(types)
	return types
}

// GetAuthFlow retrieves the flow for a type. Returns (flow, true) if registered.
func GetAuthFlow(flowType string) (AuthFlow, bool) {
	authFlowRegistryMu.RLock()
	defer authFlowRegistryMu.RUnlock()
	f, ok := authFlowRegistry[flowType]
	return f, ok
}

// AuthFlowRegistration pairs a flow type string with its flow.
// Plugins declare these in PluginInfo.AuthFlows.
type AuthFlowRegistration struct {
	Type string
	Flow AuthFlow
}

// RegisterAuthFlowsFromPlugins registers all auth flows declared by plugins.
// Called during boot after plugins are loaded. Plugin IDs are sorted to ensure
// deterministic registration order. Invalid entries (empty type, nil flow) are
// skipped.
func RegisterAuthFlowsFromPlugins() {
	pluginsMu.RLock()
	defer pluginsMu.RUnlock()

	ids := make([]string, 0, len(plugins))
	for id := range plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		plugin := plugins[id]
		for _, reg := range plugin.AuthFlows {
			if reg.Type == "" || reg.Flow == nil {
				continue
			}
			RegisterAuthFlow(reg.Type, reg.Flow)
		}
	}
}

// newAuthRequestID returns an unguessable request ID (256 bits of entropy,
// base64url without padding).
func newAuthRequestID() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate auth request id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// newCapabilityToken returns an unguessable capability token scoped to a
// single request, used to authorize polling and cancellation by the creating
// caller.
func newCapabilityToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate capability token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// extractAssertedIdentity pulls the reserved assertedIdentity option out of
// creation options, re-marshaling it as opaque JSON. Absent or nil values are
// omitted. Core never interprets the identity. A value that cannot be encoded
// is an error so creation fails closed instead of storing a request without
// its asserted identity.
func extractAssertedIdentity(opts map[string]any) (json.RawMessage, error) {
	v, ok := opts[AuthOptAssertedIdentity]
	if !ok || v == nil {
		return nil, nil
	}
	switch t := v.(type) {
	case json.RawMessage:
		if !json.Valid(t) {
			return nil, fmt.Errorf("%w: assertedIdentity: invalid JSON", ErrAuthRequestOptionUnencodable)
		}
		return append(json.RawMessage(nil), t...), nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("%w: assertedIdentity: %v", ErrAuthRequestOptionUnencodable, err)
		}
		return b, nil
	}
}

// Ensure context import is used (Context embeds context.Context).
var _ context.Context = (Context)(nil)
