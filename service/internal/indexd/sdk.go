package indexd

import (
	"context"
	"io"
	"sync"
	"time"

	"go.lumeweb.com/portal/core"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"
)

// UploadedObject abstracts a finalized SDK object so the packing loop and tests
// can work with mock objects without depending on concrete sdk.Object.
type UploadedObject interface {
	// ID returns the object's unique identifier.
	ID() types.Hash256
}

// PackedUploader abstracts the SDK's PackedUpload handle. It allows multiple
// objects to be added to a single packed upload, then finalized.
type PackedUploader interface {
	// Add adds an object's data to the packed upload. Returns bytes written.
	Add(ctx context.Context, r io.Reader) (int64, error)
	// Finalize completes the upload and returns the resulting objects.
	Finalize(ctx context.Context) ([]*sdk.Object, error)
	// Close releases resources. Safe to call multiple times.
	Close() error
}

// SpaceHandle abstracts the fork's SharedSpace subset portal needs for space
// destinations. Handle lifetime stays inside SDKAdapter: callers never hold a
// fork handle, and closing one does not interrupt transfers already started.
type SpaceHandle interface {
	// UploadPacked starts a packed upload into the space. The returned
	// handle behaves like the account-level PackedUploader; objects produced
	// still need PinObject before lookup by ID can find them.
	UploadPacked(ctx context.Context, opts ...sdk.UploadOption) (PackedUploader, error)
	// PinObject registers obj with the space's indexer record. The fork's
	// bindings seal the object's data key under the space key.
	PinObject(ctx context.Context, obj *sdk.Object) error
	// Download streams one of the space's objects, paid by the calling
	// member's account.
	Download(ctx context.Context, obj *sdk.Object, opts ...sdk.DownloadOption) (io.ReadCloser, error)
	// Object fetches and decrypts one of the space's objects by its ID.
	Object(ctx context.Context, id types.Hash256) (*sdk.Object, error)
	// DeleteObject removes one of the space's objects. Requires delete
	// permission; slabs survive until pruned.
	DeleteObject(ctx context.Context, id types.Hash256) error
	// ObjectEvents lists changes to the space's objects in order, oldest
	// first, paged by cursor. It is a diagnostic feed, not a reconciliation source.
	ObjectEvents(ctx context.Context, after sdk.EventCursor, limit int) ([]sdk.ObjectEvent, error)
}

// SDK is the subset of the siastorage SDK that the indexd renter service uses.
// Defined as an interface so the service can be tested with a mock.
type SDK interface {
	// UploadPacked creates a new packed upload handle.
	UploadPacked(ctx context.Context, opts ...sdk.UploadOption) (PackedUploader, error)
	// Download retrieves an object's data.
	Download(ctx context.Context, obj *sdk.Object, opts ...sdk.DownloadOption) (io.ReadCloser, error)
	// PinObject pins an object so it persists.
	PinObject(ctx context.Context, obj *sdk.Object) error
	// DeleteObject deletes an object by its ID.
	DeleteObject(ctx context.Context, key [32]byte) error
	// SealObject seals an object for later reconstruction.
	SealObject(obj *sdk.Object) (sdk.SealedObject, error)
	// UnsealObject reconstructs an object from its sealed form.
	UnsealObject(sealed sdk.SealedObject) (*sdk.Object, error)
	// ObjectEvents returns object events (create/update/delete) from the
	// indexer, starting from the given cursor. Used by the sealed-data
	// refresh loop to keep local sealed objects in sync with the indexer.
	ObjectEvents(ctx context.Context, cursor sdk.EventCursor, limit int) ([]sdk.ObjectEvent, error)
	// CreateSpace creates a shared space owned by the connected account and
	// returns its key material: the ed25519 public key that identifies the
	// space on the network, and the 32-byte seed that opens it (the whole
	// credential — callers persist both; see models.SpaceRegistry).
	CreateSpace(ctx context.Context, name string, metadata []byte) (publicKey [32]byte, seed [32]byte, err error)
	// SharedSpace returns a handle bound to the space identified by its 32-byte
	// key seed. The fork's SharedSpace handle lifetime stays inside the
	// adapter; callers only ever hold a SpaceHandle.
	SharedSpace(ctx context.Context, seed [32]byte) (SpaceHandle, error)
}

// sdkPackedUpload adapts *sdk.PackedUpload to PackedUploader. The fork's Add
// and Finalize take no per-call ctx; cancellation binds to the ctx passed to
// UploadPacked (its cancel token), so this adapter's ctx feeds tracing only.
type sdkPackedUpload struct {
	inner *sdk.PackedUpload
}

func (u *sdkPackedUpload) Add(ctx context.Context, r io.Reader) (int64, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.sdkPackedUpload.Add")
	defer span.End()
	n, err := u.inner.Add(r)
	if err == nil {
		span.SetAttributes(attribute.Int64("indexd.packed.bytesWritten", n))
	}
	return n, err
}

func (u *sdkPackedUpload) Finalize(ctx context.Context) ([]*sdk.Object, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.sdkPackedUpload.Finalize")
	defer span.End()
	results, err := u.inner.Finalize()
	if err == nil {
		span.SetAttributes(attribute.Int("indexd.packed.objectCount", len(results)))
	}
	return results, err
}

func (u *sdkPackedUpload) Close() error {
	return u.inner.Close()
}

// SDKAdapter wraps a concrete *sdk.SDK to satisfy the SDK interface.
// This is the production implementation — tests use mock SDKs directly.
type SDKAdapter struct {
	Inner *sdk.SDK
}

func (a *SDKAdapter) UploadPacked(ctx context.Context, opts ...sdk.UploadOption) (PackedUploader, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.SDKAdapter.UploadPacked")
	defer span.End()
	pu, err := a.Inner.UploadPacked(ctx, opts...)
	if err == nil {
		span.SetAttributes(attribute.Int("indexd.uploadOpts", len(opts)))
	}
	return &sdkPackedUpload{inner: pu}, err
}

func (a *SDKAdapter) Download(ctx context.Context, obj *sdk.Object, opts ...sdk.DownloadOption) (io.ReadCloser, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.SDKAdapter.Download")
	defer span.End()
	span.SetAttributes(
		attribute.String("indexd.siaObjectID", obj.ID().String()),
		attribute.Int("indexd.downloadOpts", len(opts)),
	)
	rc, err := a.Inner.Download(ctx, obj, opts...)
	if err != nil {
		return nil, err
	}
	return &tracedReadCloser{
		inner: rc,
		ctx:   ctx,
		objID: obj.ID().String(),
	}, nil
}

func (a *SDKAdapter) PinObject(ctx context.Context, obj *sdk.Object) error {
	ctx, span := core.TraceMethod(ctx, "indexd.SDKAdapter.PinObject")
	defer span.End()
	span.SetAttributes(attribute.String("indexd.siaObjectID", obj.ID().String()))
	return a.Inner.PinObject(ctx, obj)
}

func (a *SDKAdapter) DeleteObject(ctx context.Context, key [32]byte) error {
	ctx, span := core.TraceMethod(ctx, "indexd.SDKAdapter.DeleteObject")
	defer span.End()
	span.SetAttributes(attribute.String("indexd.siaObjectID", types.Hash256(key).String()))
	return a.Inner.DeleteObject(ctx, types.Hash256(key))
}

func (a *SDKAdapter) SealObject(obj *sdk.Object) (sdk.SealedObject, error) {
	return a.Inner.SealObject(obj)
}

func (a *SDKAdapter) UnsealObject(sealed sdk.SealedObject) (*sdk.Object, error) {
	return a.Inner.ObjectFromSealed(sealed)
}

// tracedReadCloser wraps an io.ReadCloser from the Sia SDK and creates a span
// around the actual network I/O — the time between the first Read and Close.
// The SDK's Download method returns a lazy reader (pipe + goroutine), so the
// real download happens on Read, not on the Download call itself. This wrapper
// measures that boundary without buffering or copying data.
type tracedReadCloser struct {
	inner      io.ReadCloser
	ctx        context.Context
	objID      string
	once       sync.Once
	span       trace.Span
	totalBytes int64
	startTime  time.Time
}

func (t *tracedReadCloser) Read(p []byte) (int, error) {
	t.once.Do(func() {
		_, t.span = core.TraceMethod(t.ctx, "indexd.SDKAdapter.Download.Read")
		t.span.SetAttributes(attribute.String("indexd.siaObjectID", t.objID))
		t.startTime = time.Now()
		DownloadActive.WithLabelValues(LabelOpDownload).Inc()
	})
	n, err := t.inner.Read(p)
	t.totalBytes += int64(n)
	if err != nil && err != io.EOF {
		t.span.RecordError(err)
		t.span.SetStatus(codes.Error, err.Error())
		DownloadErrors.WithLabelValues(LabelOpDownload).Inc()
	}
	return n, err
}

func (t *tracedReadCloser) Close() error {
	t.once.Do(func() {
		// If Read was never called, still create the span so it shows up
		// as a zero-byte read rather than vanishing entirely.
		_, t.span = core.TraceMethod(t.ctx, "indexd.SDKAdapter.Download.Read")
		t.startTime = time.Now()
	})
	t.span.SetAttributes(attribute.Int64("indexd.downloadBytes", t.totalBytes))
	t.span.End()

	// Record Prometheus metrics for the network I/O boundary.
	if !t.startTime.IsZero() {
		DownloadDuration.WithLabelValues(LabelOpDownload).
			Observe(time.Since(t.startTime).Seconds())
		DownloadBytes.WithLabelValues(LabelOpDownload).
			Add(float64(t.totalBytes))
		DownloadActive.WithLabelValues(LabelOpDownload).Dec()
	}
	return t.inner.Close()
}

func (a *SDKAdapter) ObjectEvents(ctx context.Context, cursor sdk.EventCursor, limit int) ([]sdk.ObjectEvent, error) {
	return a.Inner.ObjectEvents(ctx, cursor, limit)
}

// CreateSpace delegates to the fork's SDK.CreateSpace and unpacks the key
// material: Space.Key carries the seed (the whole credential), and its public
// key is derived from it via the fork's SpaceKey.PublicKey.
func (a *SDKAdapter) CreateSpace(ctx context.Context, name string, metadata []byte) ([32]byte, [32]byte, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.SDKAdapter.CreateSpace")
	defer span.End()
	span.SetAttributes(attribute.String("indexd.spaceName", name))

	space, err := a.Inner.CreateSpace(ctx, sdk.SpaceOptions{Name: name, Metadata: metadata})
	if err != nil {
		return [32]byte{}, [32]byte{}, err
	}
	seed := space.Key.Seed()
	// types.PublicKey is [32]byte underneath; the conversion is free.
	publicKey := [32]byte(space.Key.PublicKey())
	return publicKey, seed, nil
}

// SharedSpace binds a SpaceHandle to the given seed. Fork opening is local and
// cannot fail except on a closed SDK, so this returns without I/O.
func (a *SDKAdapter) SharedSpace(_ context.Context, seed [32]byte) (SpaceHandle, error) {
	return &sdkSpaceHandle{inner: a.Inner, seed: seed}, nil
}

// sdkSpaceHandle implements SpaceHandle over the fork's SDK. Fork SharedSpace
// handles are cheap to open (local, no network) and transfers started from them
// outlive Close, so every operation opens one and defers its Close.
type sdkSpaceHandle struct {
	inner *sdk.SDK
	seed  [32]byte
}

func (h *sdkSpaceHandle) open() (*sdk.SharedSpace, error) {
	return h.inner.SharedSpace(sdk.NewSpaceKey(h.seed))
}

func (h *sdkSpaceHandle) UploadPacked(ctx context.Context, opts ...sdk.UploadOption) (PackedUploader, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.sdkSpaceHandle.UploadPacked")
	defer span.End()
	space, err := h.open()
	if err != nil {
		return nil, err
	}
	// The packed upload keeps its own cancellation (bound to ctx) and survives
	// the space handle's Close, so closing here is safe.
	defer space.Close()
	pu, err := space.UploadPacked(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return &sdkPackedUpload{inner: pu}, nil
}

func (h *sdkSpaceHandle) PinObject(ctx context.Context, obj *sdk.Object) error {
	ctx, span := core.TraceMethod(ctx, "indexd.sdkSpaceHandle.PinObject")
	defer span.End()
	span.SetAttributes(attribute.String("indexd.siaObjectID", obj.ID().String()))
	space, err := h.open()
	if err != nil {
		return err
	}
	defer space.Close()
	return space.PinObject(ctx, obj)
}

func (h *sdkSpaceHandle) Download(ctx context.Context, obj *sdk.Object, opts ...sdk.DownloadOption) (io.ReadCloser, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.sdkSpaceHandle.Download")
	defer span.End()
	span.SetAttributes(
		attribute.String("indexd.siaObjectID", obj.ID().String()),
		attribute.Int("indexd.downloadOpts", len(opts)),
	)
	space, err := h.open()
	if err != nil {
		return nil, err
	}
	// A download started from the space keeps working after Close, as with
	// SDK.Download.
	defer space.Close()
	rc, err := space.Download(ctx, obj, opts...)
	if err != nil {
		return nil, err
	}
	return &tracedReadCloser{
		inner: rc,
		ctx:   ctx,
		objID: obj.ID().String(),
	}, nil
}

func (h *sdkSpaceHandle) Object(ctx context.Context, id types.Hash256) (*sdk.Object, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.sdkSpaceHandle.Object")
	defer span.End()
	span.SetAttributes(attribute.String("indexd.siaObjectID", id.String()))
	space, err := h.open()
	if err != nil {
		return nil, err
	}
	defer space.Close()
	return space.Object(ctx, id)
}

func (h *sdkSpaceHandle) DeleteObject(ctx context.Context, id types.Hash256) error {
	ctx, span := core.TraceMethod(ctx, "indexd.sdkSpaceHandle.DeleteObject")
	defer span.End()
	span.SetAttributes(attribute.String("indexd.siaObjectID", id.String()))
	space, err := h.open()
	if err != nil {
		return err
	}
	defer space.Close()
	return space.DeleteObject(ctx, id)
}

func (h *sdkSpaceHandle) ObjectEvents(ctx context.Context, after sdk.EventCursor, limit int) ([]sdk.ObjectEvent, error) {
	space, err := h.open()
	if err != nil {
		return nil, err
	}
	defer space.Close()
	return space.ObjectEvents(ctx, after, limit)
}
