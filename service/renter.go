package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	mh "github.com/multiformats/go-multihash"

	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/service/internal/indexd"
	"go.opentelemetry.io/otel/attribute"
	proto4 "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"
	"go.uber.org/zap"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func init() {
	core.RegisterService(core.ServiceInfo{
		ID: core.RENTER_SERVICE,
		Factory: func() (core.Service, []core.ContextBuilderOption, error) {
			return NewRenterService()
		},
		Metrics: indexd.GetCollectors(),
	})
}

// Compile-time assertion that RenterService implements core.RenterService.
var _ core.RenterService = (*RenterService)(nil)

// RenterService implements core.RenterService using the siastorage SDK
// and indexd.
//
// Small objects (< slabSize) are staged via a StagingBackend and packed into
// slabs by a background loop. Large objects (>= slabSize) are uploaded
// directly via UploadPacked.
//
// The implementation (FSM, packing loop, staging backend) lives in
// service/internal/indexd. This struct is the thin public wrapper that
// satisfies core.RenterService and delegates to the internal package.
type RenterService struct {
	*core.BaseComponent

	sdk            indexd.SDK
	sdkConfigured  bool
	stagingBackend indexd.StagingBackend
	slabSize       int64
	uploadOpts     []sdk.UploadOption

	// objectFootprint adapts finalized objects to the redundancy gate's footprint view. It
	// defaults to nil, in which case the concrete *sdk.Object is used directly because it
	// satisfies core.SealedFootprint; tests substitute controlled footprints instead.
	objectFootprint func(*sdk.Object) core.SealedFootprint

	packingLoopCtx    context.Context
	packingLoopCancel context.CancelFunc
	packingLoopDone   chan struct{}

	syncLoopCtx    context.Context
	syncLoopCancel context.CancelFunc
	syncLoopDone   chan struct{}

	// Per-space sealed-data refresh loop: one persisted cursor per registry row, since the account
	// feed cannot see events for space-resident objects.
	spaceSyncLoopCtx    context.Context
	spaceSyncLoopCancel context.CancelFunc
	spaceSyncLoopDone   chan struct{}
}

// NewRenterService creates a new RenterService. The SDK, staging
// backend, and slab size must be provided by the caller during initialization.
func NewRenterService() (*RenterService, []core.ContextBuilderOption, error) {
	renter := &RenterService{}

	opts := core.ContextOptions(
		core.ContextWithStartupFunc(func(ctx core.Context) error {
			if err := renter.Init(); err != nil {
				return fmt.Errorf("failed to initialize indexd renter service: %w", err)
			}
			return nil
		}),
		// Deploy-time space migration pass gated on core.storage.sia.migrate_objects.
		// Non-fatal: failures are logged loudly and boot continues, so a transient
		// indexer problem cannot brick startup.
		core.ContextWithStartupFunc(func(ctx core.Context) error {
			if !renter.Config().Config().Core.Storage.Sia.MigrateObjects {
				return nil
			}
			if !renter.sdkConfigured {
				renter.Logger().Warn("migrate_objects is enabled but the indexd SDK is not configured; skipping space migration pass")
				return nil
			}
			renter.runMigrationPass(ctx.GetContext())
			return nil
		}),
	)

	return renter, opts, nil
}

// runMigrationPass executes the eager provisioning pass followed by the object
// backfill job. Errors are logged, never fatal.
func (r *RenterService) runMigrationPass(ctx context.Context) {
	provStats, err := r.ProvisionAllSpaces(ctx)
	if err != nil {
		r.Logger().Error("eager space provisioning pass failed", zap.Error(err))
	} else {
		r.Logger().Info("eager space provisioning pass complete",
			zap.Int("ensured", provStats.Ensured),
			zap.Int("failed", provStats.Failed),
		)
	}

	migStats, err := r.MigrateObjectsToSpaces(ctx)
	if err != nil {
		r.Logger().Error("space object migration pass failed", zap.Error(err))
		return
	}
	r.Logger().Info("space object migration pass complete",
		zap.Int("total", migStats.Total),
		zap.Int("migrated", migStats.Migrated),
		zap.Int("skipped_in_space", migStats.SkippedInSpace),
		zap.Int("reupload_candidates", migStats.ReuploadCandidates),
		zap.Int("unattributable", migStats.Unattributable),
		zap.Int("errors", migStats.Errors),
	)
}

func (r *RenterService) ID() string {
	return core.RENTER_SERVICE
}

func (r *RenterService) Init() error {
	ctx := r.Context()
	if r.slabSize <= 0 {
		r.slabSize = int64(proto4.SectorSize)
	}

	// Auto-construct the SDK from config if not explicitly provided (tests
	// call SetSDK before init to inject a mock).
	if r.sdk == nil {
		siaCfg := r.Config().Config().Core.Storage.Sia
		if siaCfg.AppKey == "" || siaCfg.URL == "" {
			r.Logger().Error("indexd SDK is not configured -- run 'portal sia login' to set it up. " +
				"All renter operations will return errors until configured.")
			return nil
		}
		appKeyBytes, err := hex.DecodeString(siaCfg.AppKey)
		if err != nil {
			return fmt.Errorf("invalid indexd app key: %w", err)
		}
		appKey := types.PrivateKey(appKeyBytes)

		builder, err := sdk.NewBuilder(siaCfg.URL, core.PortalAppMetadata())
		if err != nil {
			return fmt.Errorf("failed to create indexd builder: %w", err)
		}
		// The fork has no per-builder logger; SetLogger configures the native library globally.
		sdk.SetLogger(r.Logger().Logger)
		sdkClient, err := builder.Connect(ctx.GetContext(), appKey)
		if err != nil {
			return fmt.Errorf("failed to create indexd SDK: %w", err)
		}
		r.sdk = &indexd.SDKAdapter{Inner: sdkClient}
	}
	r.sdkConfigured = true

	// Build upload options from config.
	siaCfg := r.Config().Config().Core.Storage.Sia
	if siaCfg.DataShards > 0 && siaCfg.ParityShards > 0 {
		r.uploadOpts = []sdk.UploadOption{
			sdk.WithRedundancy(siaCfg.DataShards, siaCfg.ParityShards),
		}
		r.Logger().Info("configured Sia redundancy",
			zap.Uint8("dataShards", siaCfg.DataShards),
			zap.Uint8("parityShards", siaCfg.ParityShards),
		)
	}

	// Auto-create the staging backend if not explicitly set.
	if r.stagingBackend == nil {
		siaCfg := r.Config().Config().Core.Storage.Sia
		switch siaCfg.StagingType {
		case "memory":
			r.stagingBackend = indexd.NewMemoryStagingBackend()
			r.Logger().Info("using in-memory staging backend (not durable across restarts)")
		default: // "s3" or "" (empty defaults to s3)
			s3Cfg := r.Config().Config().Core.Storage.S3
			if s3Cfg.Endpoint == "" || s3Cfg.BufferBucket == "" {
				return fmt.Errorf("staging backend is not configured and no S3 fallback config found")
			}
			sb, err := indexd.NewS3StagingBackend(ctx.GetContext(), siaCfg, s3Cfg, ensureHttpPrefix)
			if err != nil {
				return fmt.Errorf("failed to create staging backend: %w", err)
			}
			r.stagingBackend = sb
		}
	}

	// Start the background packing loop (idempotent — skip if already running).
	if r.packingLoopCancel == nil {
		r.packingLoopCtx, r.packingLoopCancel = context.WithCancel(ctx.GetContext())
		r.packingLoopDone = make(chan struct{})
		packingCfg := indexd.PackingLoopCfg{
			Component:      r,
			Logger:         r.Logger(),
			SDK:            r.sdk,
			StagingBackend: r.stagingBackend,
			SlabSize:       r.slabSize,
		}
		go indexd.PackingLoop(r.packingLoopCtx, packingCfg, r.packingLoopDone)
	}

	// Start the sealed-data refresh loop. This periodically syncs object
	// events from the indexer to keep sealed_data fresh (slab locations
	// can change as hosts go up/down). Only run if the SDK is configured.
	// Idempotent — skip if already running.
	if r.sdkConfigured && r.syncLoopCancel == nil {
		r.syncLoopCtx, r.syncLoopCancel = context.WithCancel(ctx.GetContext())
		r.syncLoopDone = make(chan struct{})
		syncCfg := indexd.SyncLoopCfg{
			Component: r,
			Logger:    r.Logger(),
			SDK:       r.sdk,
		}
		go indexd.SealedDataSyncLoop(r.syncLoopCtx, syncCfg, r.syncLoopDone)
	}

	// Start the per-space refresh loop under the same SDK gate and goroutine lifecycle as the account
	// loop; idempotent, skipped when already running.
	if r.sdkConfigured && r.spaceSyncLoopCancel == nil {
		r.spaceSyncLoopCtx, r.spaceSyncLoopCancel = context.WithCancel(ctx.GetContext())
		r.spaceSyncLoopDone = make(chan struct{})
		spaceSyncCfg := indexd.SpaceSyncLoopCfg{
			Component: r,
			Logger:    r.Logger(),
			SDK:       r.sdk,
		}
		go indexd.SpaceSealedDataSyncLoop(r.spaceSyncLoopCtx, spaceSyncCfg, r.spaceSyncLoopDone)
	}

	return nil
}

// errSDKNotConfigured is returned when the SDK is not configured.
var errSDKNotConfigured = errors.New("indexd SDK is not configured -- run 'portal sia login'")

// SetSDK configures the siastorage SDK client. Must be called before Init.
func (r *RenterService) SetSDK(sdk indexd.SDK) {
	r.sdk = sdk
	r.sdkConfigured = true
}

// SetStagingBackend configures the staging backend for small objects. Must be
// called before Init.
func (r *RenterService) SetStagingBackend(sb indexd.StagingBackend) {
	r.stagingBackend = sb
}

// SetSlabSize configures the slab size threshold. Must be called before Init.
func (r *RenterService) SetSlabSize(size int64) {
	r.slabSize = size
}

// SetUploadOpts configures upload options (e.g. redundancy). Must be called
// before Init.
func (r *RenterService) SetUploadOpts(opts []sdk.UploadOption) {
	r.uploadOpts = opts
}

// CreateBucketIfNotExists is a no-op. indexd has no bucket concept.
func (r *RenterService) CreateBucketIfNotExists(bucket string) error {
	return nil
}

// ensureSDK returns errSDKNotConfigured if the SDK was not set up during init.
func (r *RenterService) ensureSDK() error {
	if !r.sdkConfigured {
		return errSDKNotConfigured
	}
	return nil
}

// UploadObject uploads an object to Sia via the siastorage SDK. Objects larger
// than or equal to the slab size are uploaded directly. Smaller objects are
// staged and packed by the background loop.
func (r *RenterService) UploadObject(ctx context.Context, file io.Reader, bucket string, fileName string, hash []byte) error {
	ctx, span := core.TraceMethod(ctx, "RenterService.UploadObject")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
		attribute.Int64("renter.slabSize", r.slabSize),
	)
	if err := r.ensureSDK(); err != nil {
		return err
	}
	// If the reader is seekable, stat it for size without buffering.
	if rs, ok := file.(io.ReadSeeker); ok {
		if pos, err := rs.Seek(0, io.SeekEnd); err == nil {
			if _, err := rs.Seek(0, io.SeekStart); err == nil {
				if pos < r.slabSize {
					return r.uploadStaged(ctx, rs, bucket, fileName, pos, hash)
				}
				return r.uploadDirect(ctx, rs, bucket, fileName, hash)
			}
		}
	}

	// Non-seekable reader: buffer to a temp file to determine size.
	tmpFile, err := os.CreateTemp("", "indexd-upload-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	defer os.Remove(tmpFile.Name())
	defer tmpFile.Close()

	n, err := io.Copy(tmpFile, file)
	if err != nil {
		return fmt.Errorf("failed to buffer upload: %w", err)
	}

	// Route based on size: small objects are staged for packing, large ones
	// are uploaded directly.
	if n < r.slabSize {
		if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("failed to seek temp file: %w", err)
		}
		return r.uploadStaged(ctx, tmpFile, bucket, fileName, n, hash)
	}

	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("failed to seek temp file: %w", err)
	}
	return r.uploadDirect(ctx, tmpFile, bucket, fileName, hash)
}

// findRenterObject looks up a RenterObject by protocol and object key.
func (r *RenterService) findRenterObject(ctx context.Context, bucket, fileName string) (*models.RenterObject, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.findRenterObject")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
	)
	var obj models.RenterObject
	if err := r.DB().WithContext(ctx).Where("protocol = ? AND object_key = ?", bucket, fileName).First(&obj).Error; err != nil {
		return nil, err
	}
	return &obj, nil
}

// objectAlreadyUploaded returns true if a RenterObject exists in any state
// other than "deleting". This makes uploads idempotent — concurrent or retried
// uploads of the same key short-circuit instead of re-uploading and hitting a
// duplicate key constraint on the unique index (Protocol, ObjectKey).
//
// A row in "staged" or "packing" means the object is already in-flight: the
// data was written to the staging backend (staged) or is being uploaded
// (packing). Re-uploading would duplicate the work and violate the unique
// constraint. A row in "deleting" means the object is being torn down — the
// new upload should be allowed to proceed and create a fresh row.
func (r *RenterService) objectAlreadyUploaded(ctx context.Context, bucket, fileName string) bool {
	existing, err := r.findRenterObject(ctx, bucket, fileName)
	if err != nil {
		return false
	}
	return existing.Status != models.RenterObjectStatusDeleting
}

// spaceMetadata is the metadata blob persisted with every shared space on the
// indexer. It is built only from EnsureSpace's validated arguments, so Protocol
// is always present; Version keeps later blob shapes distinguishable.
type spaceMetadata struct {
	Version  int    `json:"v"`
	Protocol string `json:"protocol"`
}

// spaceMetadataVersion is the blob shape written at provisioning.
const spaceMetadataVersion = 1

// EnsureSpace returns the user's shared space for protocol, provisioning it on the
// indexer when absent. UNIQUE(user_id, protocol) settles races: the loser re-fetches
// the winner's row. Identity lives in this row and the key; the indexer sees a label.
func (r *RenterService) EnsureSpace(ctx context.Context, userID uint, protocol string) (*models.RenterSpace, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.EnsureSpace")
	defer span.End()
	span.SetAttributes(
		attribute.Int64("renter.userID", int64(userID)),
		attribute.String("renter.protocol", protocol),
	)
	if err := r.ensureSDK(); err != nil {
		return nil, err
	}

	var existing models.RenterSpace
	err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Where("user_id = ? AND protocol = ?", userID, protocol).First(&existing)
	})
	if err == nil {
		return &existing, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("failed to look up space registry: %w", err)
	}

	metadata, err := json.Marshal(spaceMetadata{Version: spaceMetadataVersion, Protocol: protocol})
	if err != nil {
		return nil, fmt.Errorf("failed to encode space metadata: %w", err)
	}

	publicKey, seed, err := r.sdk.CreateSpace(ctx, protocol, metadata)
	if err != nil {
		return nil, fmt.Errorf("failed to create space on indexer: %w", err)
	}

	row := models.RenterSpace{
		UserID:         userID,
		Protocol:       protocol,
		SpacePublicKey: hex.EncodeToString(publicKey[:]),
		SpaceKeySeed:   hex.EncodeToString(seed[:]),
	}
	err = db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Create(&row)
	})
	if err != nil {
		if db.IsDuplicateKeyError(err) {
			// Lost the unique (user_id, protocol) insert race: return the
			// winner's row. The space just created on the indexer is orphaned
			// — the SDK interface has no DeleteSpace — so log it for cleanup.
			r.Logger().Warn("concurrent EnsureSpace won the registry race; orphaned space left on indexer",
				zap.Int64("userID", int64(userID)),
				zap.String("protocol", protocol),
			)
			var winner models.RenterSpace
			if refetchErr := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
				return db.WithContext(ctx).Where("user_id = ? AND protocol = ?", userID, protocol).First(&winner)
			}); refetchErr != nil {
				return nil, fmt.Errorf("duplicate space registry row vanished on re-fetch: %w", refetchErr)
			}
			return &winner, nil
		}
		return nil, fmt.Errorf("failed to persist space registry: %w", err)
	}

	r.Logger().Info("created shared space",
		zap.Int64("userID", int64(userID)),
		zap.String("protocol", protocol),
		zap.String("spacePublicKey", row.SpacePublicKey),
	)
	return &row, nil
}

// decodeSpaceSeed hex-decodes a RenterSpace key seed into the 32 bytes
// the fork's SpaceKey takes.
func decodeSpaceSeed(space *models.RenterSpace) ([32]byte, error) {
	var seed [32]byte
	raw, err := hex.DecodeString(space.SpaceKeySeed)
	if err != nil {
		return seed, fmt.Errorf("invalid space key seed in registry: %w", err)
	}
	if len(raw) != 32 {
		return seed, fmt.Errorf("space key seed must be 32 bytes, got %d", len(raw))
	}
	copy(seed[:], raw)
	return seed, nil
}

// pinAndStore pins a finalized SDK object through the account SDK,
// seals it, and persists a RenterObject row. On any failure after pinning, the
// SDK object is deleted to prevent orphans.
func (r *RenterService) pinAndStore(ctx context.Context, obj *sdk.Object, bucket, fileName string, hash []byte, size int64) error {
	return r.pinAndStoreVia(ctx, obj, bucket, fileName, hash, size,
		func(ctx context.Context, o *sdk.Object) error { return r.sdk.PinObject(ctx, o) },
		func(ctx context.Context, id types.Hash256) error { return r.sdk.DeleteObject(ctx, id) },
	)
}

// pinAndStoreVia is pinAndStore parameterized by destination: the account SDK or
// a space handle. Metadata embedding, sealing, marshalling, row creation and
// orphan cleanup stay identical across both.
func (r *RenterService) pinAndStoreVia(ctx context.Context, obj *sdk.Object, bucket, fileName string, hash []byte, size int64,
	pin func(context.Context, *sdk.Object) error,
	cleanup func(context.Context, types.Hash256) error,
) error {
	ctx, span := core.TraceMethod(ctx, "RenterService.pinAndStoreVia")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
		attribute.Int64("renter.size", size),
		attribute.String("renter.siaObjectID", obj.ID().String()),
	)

	objMeta, err := indexd.SetObjectMetadata(obj, bucket, fileName)
	if err != nil {
		return fmt.Errorf("failed to set object metadata: %w", err)
	}

	if err := pin(ctx, objMeta); err != nil {
		if delErr := cleanup(ctx, obj.ID()); delErr != nil {
			r.Logger().Error("failed to cleanup finalized object after pin failure",
				zap.String("siaObjectID", obj.ID().String()), zap.Error(delErr))
		}
		return fmt.Errorf("failed to pin object: %w", err)
	}

	sealed, err := r.sdk.SealObject(objMeta)
	if err != nil {
		if delErr := cleanup(ctx, obj.ID()); delErr != nil {
			r.Logger().Error("failed to cleanup pinned object after seal failure",
				zap.String("siaObjectID", obj.ID().String()), zap.Error(delErr))
		}
		return fmt.Errorf("failed to seal object: %w", err)
	}

	// The sealed footprint must meet the configured expansion before a row is persisted.
	if err := r.checkRedundancy([]core.SealedFootprint{r.footprintOf(objMeta)}); err != nil {
		if delErr := cleanup(ctx, obj.ID()); delErr != nil {
			r.Logger().Error("failed to cleanup pinned object after redundancy check failure",
				zap.String("siaObjectID", obj.ID().String()), zap.Error(delErr))
		}
		return err
	}

	sealedJSON, err := json.Marshal(sealed)
	if err != nil {
		if delErr := cleanup(ctx, obj.ID()); delErr != nil {
			r.Logger().Error("failed to cleanup pinned object after marshal failure",
				zap.String("siaObjectID", obj.ID().String()), zap.Error(delErr))
		}
		return fmt.Errorf("failed to marshal sealed object: %w", err)
	}

	siaObjectID := objMeta.ID().String()
	siaObj := models.RenterObject{
		Protocol:    bucket,
		Bucket:      bucket,
		ObjectKey:   fileName,
		SiaObjectID: siaObjectID,
		SealedData:  datatypes.JSON(sealedJSON),
		Size:        size,
		Status:      models.RenterObjectStatusUploaded,
	}

	if err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Create(&siaObj)
	}); err != nil {
		if delErr := cleanup(ctx, obj.ID()); delErr != nil {
			r.Logger().Error("failed to cleanup pinned object after DB error",
				zap.String("siaObjectID", siaObjectID), zap.Error(delErr))
		}
		return fmt.Errorf("failed to create sia_object record: %w", err)
	}

	r.Logger().Info("uploaded object to Sia",
		zap.String("bucket", bucket),
		zap.String("objectKey", fileName),
		zap.String("siaObjectID", siaObjectID),
		zap.Int64("size", size),
	)
	return nil
}

// footprintOf returns the gate's footprint view of obj through the instance adapter. When no
// adapter is set the concrete object is returned directly, since *sdk.Object satisfies
// core.SealedFootprint.
func (r *RenterService) footprintOf(obj *sdk.Object) core.SealedFootprint {
	if r.objectFootprint != nil {
		return r.objectFootprint(obj)
	}
	return obj
}

// checkRedundancy fails closed when any object's encoded footprint is below the configured
// expansion; core.CheckSealedRedundancy holds the shared threshold formula and skip semantics.
func (r *RenterService) checkRedundancy(objs []core.SealedFootprint) error {
	cfg := r.Config()
	if cfg == nil {
		return nil
	}
	return core.CheckSealedRedundancy(cfg.Config(), objs)
}

// uploadDirect uploads a single object via UploadPacked, pins it, and stores
// the sealed object in the database.
func (r *RenterService) uploadDirect(ctx context.Context, reader io.Reader, bucket string, fileName string, hash []byte) error {
	ctx, span := core.TraceMethod(ctx, "RenterService.uploadDirect")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
	)
	if r.objectAlreadyUploaded(ctx, bucket, fileName) {
		r.Logger().Debug("object already uploaded, skipping",
			zap.String("bucket", bucket),
			zap.String("objectKey", fileName),
		)
		return nil
	}

	upload, err := r.sdk.UploadPacked(ctx, r.uploadOpts...)
	if err != nil {
		return fmt.Errorf("failed to create packed upload: %w", err)
	}
	defer upload.Close()

	n, err := upload.Add(ctx, reader)
	if err != nil {
		return fmt.Errorf("failed to add object to packed upload: %w", err)
	}

	objects, err := upload.Finalize(ctx)
	if err != nil {
		return fmt.Errorf("failed to finalize packed upload: %w", err)
	}
	if len(objects) == 0 {
		return fmt.Errorf("packed upload finalized with no objects")
	}

	return r.pinAndStore(ctx, objects[0], bucket, fileName, hash, n)
}

// uploadStaged stores a small object in the staging backend and records a
// RenterObject row with an empty SiaObjectID. The background packing loop will
// pick it up, pack it into a slab, and update the row.
func (r *RenterService) uploadStaged(ctx context.Context, reader io.Reader, bucket string, fileName string, size int64, hash []byte) error {
	ctx, span := core.TraceMethod(ctx, "RenterService.uploadStaged")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
		attribute.Int64("renter.size", size),
	)
	if r.objectAlreadyUploaded(ctx, bucket, fileName) {
		r.Logger().Debug("object already uploaded, skipping staging",
			zap.String("bucket", bucket),
			zap.String("objectKey", fileName),
		)
		return nil
	}

	stagingKey, err := r.stagingBackend.Put(ctx, reader)
	if err != nil {
		return fmt.Errorf("failed to stage object: %w", err)
	}

	siaObj := models.RenterObject{
		Protocol:   bucket,
		Bucket:     bucket,
		ObjectKey:  fileName,
		StagingKey: stagingKey,
		Size:       size,
		Status:     models.RenterObjectStatusStaged,
	}

	if err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Create(&siaObj)
	}); err != nil {
		// Best effort cleanup of staged data if DB write fails.
		if delErr := r.stagingBackend.Delete(ctx, stagingKey); delErr != nil {
			r.Logger().Error("failed to cleanup staged object after DB error",
				zap.String("stagingKey", stagingKey),
				zap.Error(delErr),
			)
		}
		return fmt.Errorf("failed to create sia_object record: %w", err)
	}

	r.Logger().Debug("staged small object for packing",
		zap.String("bucket", bucket),
		zap.String("objectKey", fileName),
		zap.String("stagingKey", stagingKey),
		zap.Int64("size", size),
	)

	return nil
}

// UploadObjectMultipart streams params.ReaderFactory through the caller's shared
// space for params.Bucket's protocol (provisioned via EnsureSpace). The packing
// loop serves only UploadObject.
func (r *RenterService) UploadObjectMultipart(ctx context.Context, params *core.MultipartUploadParams) error {
	ctx, span := core.TraceMethod(ctx, "RenterService.UploadObjectMultipart")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", params.Bucket),
		attribute.String("renter.objectKey", params.FileName),
		attribute.Int64("renter.size", int64(params.Size)),
		attribute.Int64("renter.userID", int64(params.UserID)),
	)
	if err := r.ensureSDK(); err != nil {
		return err
	}
	bucket := params.Bucket
	fileName := params.FileName

	// Spaces are keyed per (user, protocol), so an upload without user identity
	// has no destination. User identity does not flow through context or
	// StorageUploadRequest; callers must set params.UserID explicitly.
	if params.UserID == 0 {
		return core.ErrUploadUserRequired
	}

	// A row for this key suppresses the space upload. Sealed records are routed by reference so that
	// success means something was stored; staged or packing rows return a no-op, since failing
	// them would break a client retrying an upload mid-flight.
	existing, err := r.findRenterObject(ctx, bucket, fileName)
	if err == nil && existing.Status != models.RenterObjectStatusDeleting {
		if existing.Status == models.RenterObjectStatusUploaded {
			return r.ImportObjectToSpace(ctx, params.UserID, bucket, []byte(fileName))
		}
		r.Logger().Debug("object in flight for key, skipping multipart upload",
			zap.String("bucket", bucket),
			zap.String("objectKey", fileName),
			zap.String("status", string(existing.Status)),
		)
		return nil
	}

	space, err := r.EnsureSpace(ctx, params.UserID, bucket)
	if err != nil {
		return fmt.Errorf("failed to ensure space for multipart upload: %w", err)
	}

	return r.uploadToSpace(ctx, params, space)
}

// uploadToSpace streams params.ReaderFactory into space via a packed upload and
// pin on the fork's SharedSpace handle. Sealing stays account-key based, so
// reads/deletes need OwnerUserID provenance.
func (r *RenterService) uploadToSpace(ctx context.Context, params *core.MultipartUploadParams, space *models.RenterSpace) error {
	ctx, span := core.TraceMethod(ctx, "RenterService.uploadToSpace")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", params.Bucket),
		attribute.String("renter.objectKey", params.FileName),
		attribute.Int64("renter.size", int64(params.Size)),
	)

	seed, err := decodeSpaceSeed(space)
	if err != nil {
		return err
	}
	handle, err := r.sdk.SharedSpace(ctx, seed)
	if err != nil {
		return fmt.Errorf("failed to open space handle: %w", err)
	}

	// One Add() call carries the whole object; unknown size (<=0) passes max
	// uint so the reader runs to EOF.
	end := uint(params.Size)
	if params.Size <= 0 {
		end = ^uint(0)
	}
	reader, err := params.ReaderFactory(0, end)
	if err != nil {
		return fmt.Errorf("failed to create reader: %w", err)
	}
	defer reader.Close()

	upload, err := handle.UploadPacked(ctx, r.uploadOpts...)
	if err != nil {
		return fmt.Errorf("failed to create space packed upload: %w", err)
	}
	defer upload.Close()

	totalWritten, err := upload.Add(ctx, reader)
	if err != nil {
		return fmt.Errorf("failed to add object to space packed upload: %w", err)
	}

	objects, err := upload.Finalize(ctx)
	if err != nil {
		return fmt.Errorf("failed to finalize space packed upload: %w", err)
	}
	if len(objects) == 0 {
		return fmt.Errorf("space packed upload finalized with no objects")
	}

	return r.pinAndStoreVia(ctx, objects[0], params.Bucket, params.FileName, params.Hash, totalWritten,
		func(ctx context.Context, o *sdk.Object) error { return handle.PinObject(ctx, o) },
		func(ctx context.Context, id types.Hash256) error { return handle.DeleteObject(ctx, id) },
	)
}

// GetObject retrieves an object from Sia or the staging backend, depending
// on its state. Resolution contract: user-context fetches resolve through the caller's space
// membership. Context-free fetches read the global row and its app-key SealedData. The account
// copy is the fallback for rows without a registered space.
func (r *RenterService) GetObject(ctx context.Context, bucket string, fileName string, options core.DownloadOptions) (io.ReadCloser, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.GetObject")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
	)
	if err := r.ensureSDK(); err != nil {
		return nil, err
	}
	siaObj, err := r.findSiaObject(ctx, bucket, fileName)
	if err != nil {
		return nil, err
	}
	if siaObj == nil {
		return nil, fmt.Errorf("object not found: %s/%s", bucket, fileName)
	}

	// If staged or packing, read from staging backend.
	if siaObj.Status == models.RenterObjectStatusStaged || siaObj.Status == models.RenterObjectStatusPacking {
		offset := int64(0)
		length := int64(-1) // -1 means read all
		if options.Range != nil {
			offset = options.Range.Offset
			if options.Range.Length > 0 {
				length = options.Range.Length
			}
		}
		return r.stagingBackend.Get(ctx, siaObj.StagingKey, offset, length)
	}

	// If uploaded, unseal and download from SDK.
	if siaObj.SiaObjectID == "" {
		return nil, fmt.Errorf("object has no sia_object_id and no staging_key: %s/%s", bucket, fileName)
	}

	var sealed sdk.SealedObject
	if err := json.Unmarshal(siaObj.SealedData, &sealed); err != nil {
		return nil, fmt.Errorf("failed to unmarshal sealed object: %w", err)
	}

	obj, err := r.sdk.UnsealObject(sealed)
	if err != nil {
		return nil, fmt.Errorf("failed to unseal object: %w", err)
	}

	var dlOpts []sdk.DownloadOption
	if options.Range != nil && options.Range.Length > 0 {
		dlOpts = append(dlOpts, sdk.WithDownloadRange(uint64(options.Range.Offset), uint64(options.Range.Length)))
	} else if options.Range != nil && options.Range.Offset > 0 {
		dlOpts = append(dlOpts, sdk.WithDownloadRange(uint64(options.Range.Offset), 0))
	}

	// When the caller supplies the owner (write-once provenance from the upload
	// row), prefer the owner's shared space for bucket's protocol. The account
	// path remains the fallback for account-stored rows and callers without owner context.
	if options.OwnerUserID != 0 {
		reader, serr := r.downloadViaSpace(ctx, obj, options.OwnerUserID, bucket, dlOpts)
		if serr == nil {
			return reader, nil
		}
		r.Logger().Debug("space download unavailable; falling back to account path",
			zap.Uint("ownerUserID", options.OwnerUserID),
			zap.String("bucket", bucket),
			zap.String("objectKey", fileName),
			zap.Error(serr),
		)
	}

	return r.sdk.Download(ctx, obj, dlOpts...)
}

// downloadViaSpace downloads obj through the shared space handle registered
// for (ownerUserID, protocol). It returns an error when no registry row exists
// or the space fetch fails; the caller decides on fallback to the account path.
func (r *RenterService) downloadViaSpace(ctx context.Context, obj *sdk.Object, ownerUserID uint, protocol string, dlOpts []sdk.DownloadOption) (io.ReadCloser, error) {
	space, err := r.findSpaceRow(ctx, ownerUserID, protocol)
	if err != nil {
		return nil, err
	}
	if space == nil {
		return nil, fmt.Errorf("no space registry row for user %d protocol %q", ownerUserID, protocol)
	}
	seed, err := decodeSpaceSeed(space)
	if err != nil {
		return nil, err
	}
	handle, err := r.sdk.SharedSpace(ctx, seed)
	if err != nil {
		return nil, fmt.Errorf("failed to open space handle: %w", err)
	}
	return handle.Download(ctx, obj, dlOpts...)
}

// findSpaceRow returns the renter_spaces registry row for (userID, protocol),
// or nil when no row exists. Unlike EnsureSpace it never provisions.
func (r *RenterService) findSpaceRow(ctx context.Context, userID uint, protocol string) (*models.RenterSpace, error) {
	var row models.RenterSpace
	err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Where("user_id = ? AND protocol = ?", userID, protocol).First(&row)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// GetObjectMetadata returns metadata for an object. This is a local DB query
// -- no network call is made.
func (r *RenterService) GetObjectMetadata(ctx context.Context, bucket string, fileName string) (*core.ObjectMetadata, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.GetObjectMetadata")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
	)
	if err := r.ensureSDK(); err != nil {
		return nil, err
	}
	siaObj, err := r.findSiaObject(ctx, bucket, fileName)
	if err != nil {
		return nil, err
	}
	if siaObj == nil {
		return nil, gorm.ErrRecordNotFound
	}

	return &core.ObjectMetadata{
		Bucket:  siaObj.Bucket,
		Key:     siaObj.ObjectKey,
		Size:    siaObj.Size,
		ModTime: siaObj.UpdatedAt,
	}, nil
}

// DeleteObject deletes an object from Sia or the staging backend, and removes
// the DB row. Uses CAS on the Status field to prevent races with the packing
// loop: if the object is in "packing" state, the delete fails because the
// packing loop is actively uploading it. The packing loop will detect the
// deletion via its own CAS (packing->uploaded) failing and clean up the
// orphaned SDK object.
func (r *RenterService) DeleteObject(ctx context.Context, bucket string, fileName string) error {
	return r.deleteObject(ctx, 0, bucket, fileName, nil)
}

// DeleteObjectForUser deletes an artifact, routing the indexer-side delete through
// userID's shared space when a registry row exists for (userID, bucket), else the
// account path. Staged rows are unaffected (the staging backend is owner-independent).
func (r *RenterService) DeleteObjectForUser(ctx context.Context, userID uint, bucket string, fileName string) error {
	return r.deleteObject(ctx, userID, bucket, fileName, nil)
}

// DeleteObjectWithProvenance runs the copy-scoped delete with the reference guard active: it
// carries the content hash so the guard can resolve references by (protocol, hash). In-repo
// callers (storage service, reclaim cron) route through it; interface-only callers keep the
// plain methods above, which run the same flow without the guard until provenance threading
// reaches them.
func (r *RenterService) DeleteObjectWithProvenance(ctx context.Context, ownerUserID uint, bucket string, fileName string, contentHash mh.Multihash) error {
	return r.deleteObject(ctx, ownerUserID, bucket, fileName, contentHash)
}

func (r *RenterService) deleteObject(ctx context.Context, ownerUserID uint, bucket string, fileName string, contentHash mh.Multihash) error {
	ctx, span := core.TraceMethod(ctx, "RenterService.DeleteObject")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
		attribute.Int64("renter.ownerUserID", int64(ownerUserID)),
	)
	if err := r.ensureSDK(); err != nil {
		return err
	}
	siaObj, err := r.findSiaObject(ctx, bucket, fileName)
	if err != nil {
		return err
	}
	if siaObj == nil {
		return nil // already deleted
	}

	// Parse the Sia object ID before transitioning state, so a parse
	// failure does not leave the object stuck in "deleting".
	var siaObjID [32]byte
	if siaObj.SiaObjectID != "" {
		siaObjID, err = parseSiaObjectID(siaObj.SiaObjectID)
		if err != nil {
			return fmt.Errorf("failed to parse sia_object_id: %w", err)
		}
	}

	// Reference guard runs before any byte is destroyed. A delete that targets the owner's own
	// space copy may remove it while references remain; shared account-path bytes (owner 0, or
	// no registry row for the owner) are the same artifact every dedup user reads and must
	// survive. Without provenance the guard cannot run and the delete proceeds unconditionally.
	if len(contentHash) > 0 {
		refs, err := r.countLiveContentReferences(ctx, bucket, contentHash)
		if err != nil {
			return fmt.Errorf("failed to check content references for %q: %w", fileName, err)
		}
		if refs > 0 {
			shared := ownerUserID == 0
			if !shared {
				space, serr := r.findSpaceRow(ctx, ownerUserID, bucket)
				if serr != nil {
					return fmt.Errorf("failed to look up space row for user %d protocol %q: %w", ownerUserID, bucket, serr)
				}
				shared = space == nil
			}
			if shared {
				r.Logger().Debug("content still referenced; shared account bytes untouched",
					zap.String("protocol", bucket),
					zap.String("objectKey", fileName),
					zap.Int64("references", refs),
				)
				return nil
			}
			// Copy-scoped success: this caller's space copy goes, the ledger row outlives
			// every reference and stays untouched. Backing failure stays warn-only.
			if siaObj.SiaObjectID != "" {
				if err := r.deleteBacking(ctx, ownerUserID, bucket, siaObjID); err != nil {
					r.Logger().Warn("failed to delete object from SDK",
						zap.String("siaObjectID", siaObj.SiaObjectID),
						zap.Error(err),
					)
				}
			}
			r.Logger().Debug("content still referenced; ledger row retained",
				zap.String("protocol", bucket),
				zap.String("objectKey", fileName),
				zap.Int64("references", refs),
			)
			return nil
		}
	}

	// FSM CAS transition: current state -> deleting.
	// The FSM validates that the current state is a legal source for the
	// "delete" event (staged or uploaded). If the object is "packing", the
	// FSM rejects the transition -- the packing loop is actively uploading it
	// and will detect the deletion via its own CAS (packing->uploaded) failing.
	rowsAffected, err := indexd.TransitionState(r, ctx, siaObj.ID, siaObj.Status, models.RenterObjectStatusDeleting)
	if err != nil {
		return fmt.Errorf("FSM transition %s->deleting failed: %w", siaObj.Status, err)
	}

	if rowsAffected == 0 {
		// Object state changed between read and CAS -- another goroutine
		// (e.g. packing loop) modified it.
		return fmt.Errorf("cannot delete object %s/%s: state changed during delete (was %s)", bucket, fileName, siaObj.Status)
	}

	// Zero references remain (or no provenance): delete the ledger row before the stored bytes,
	// so a CAS loss above leaves everything intact and a failed row delete stays re-surfacable
	// by the reclaim redrive pass with the bytes still present.
	if err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Unscoped().Delete(siaObj)
	}); err != nil {
		return fmt.Errorf("failed to delete sia_object record: %w", err)
	}

	if siaObj.SiaObjectID != "" {
		if err := r.deleteBacking(ctx, ownerUserID, bucket, siaObjID); err != nil {
			r.Logger().Warn("failed to delete object from SDK",
				zap.String("siaObjectID", siaObj.SiaObjectID),
				zap.Error(err),
			)
		}
	}

	// If staged, delete from staging backend.
	if siaObj.StagingKey != "" {
		if err := r.stagingBackend.Delete(ctx, siaObj.StagingKey); err != nil {
			r.Logger().Warn("failed to delete staged object",
				zap.String("stagingKey", siaObj.StagingKey),
				zap.Error(err),
			)
		}
	}

	return nil
}

// countLiveContentReferences runs the shared reference guard under the component lock, with a
// session clone and per-attempt reset because RetryOnLock may re-run the callback after a lock
// error and AddError mutates its receiver.
func (r *RenterService) countLiveContentReferences(ctx context.Context, protocol string, hash mh.Multihash) (int64, error) {
	var refs int64
	err := db.RetryableComponentLock(r, func(tx *gorm.DB) *gorm.DB {
		refs = 0
		txn := tx.Session(&gorm.Session{NewDB: true}).WithContext(ctx)
		n, cerr := countContentReferences(txn, protocol, hash, 0)
		if cerr != nil {
			txn.AddError(cerr)
			return txn
		}
		refs = n
		return txn
	})
	if err != nil {
		return 0, err
	}
	return refs, nil
}

// deleteBacking removes the indexer object for siaObjID. No registry row means the
// copy can only live in the account path; a space-path failure is returned so the
// caller logs it instead of deleting an object that was never there.
func (r *RenterService) deleteBacking(ctx context.Context, ownerUserID uint, protocol string, siaObjID [32]byte) error {
	if ownerUserID == 0 {
		return r.sdk.DeleteObject(ctx, siaObjID)
	}

	space, err := r.findSpaceRow(ctx, ownerUserID, protocol)
	if err != nil {
		return fmt.Errorf("failed to look up space row for user %d protocol %q: %w", ownerUserID, protocol, err)
	}
	if space == nil {
		return r.sdk.DeleteObject(ctx, siaObjID)
	}

	seed, err := decodeSpaceSeed(space)
	if err != nil {
		return fmt.Errorf("failed to decode space seed for user %d protocol %q: %w", ownerUserID, protocol, err)
	}
	handle, err := r.sdk.SharedSpace(ctx, seed)
	if err != nil {
		return fmt.Errorf("failed to open space handle for user %d protocol %q: %w", ownerUserID, protocol, err)
	}
	if err := handle.DeleteObject(ctx, siaObjID); err != nil {
		return fmt.Errorf("failed to delete object from space for user %d protocol %q: %w", ownerUserID, protocol, err)
	}
	return nil
}

// DeleteObjectMetadata is the same as DeleteObject -- the SDK manages metadata
// internally, so we just delete the object and DB row.
func (r *RenterService) DeleteObjectMetadata(ctx context.Context, bucket string, fileName string) error {
	return r.DeleteObject(ctx, bucket, fileName)
}

// UploadExists checks if an object already exists in the database.
func (r *RenterService) UploadExists(ctx context.Context, bucket string, fileName string) (bool, *models.RenterObject, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.UploadExists")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
	)
	if err := r.ensureSDK(); err != nil {
		return false, nil, err
	}
	siaObj, err := r.findSiaObject(ctx, bucket, fileName)
	if err != nil {
		return false, nil, err
	}
	return siaObj != nil, siaObj, nil
}

// SlabSize returns the slab size threshold for the packing loop.
func (r *RenterService) SlabSize(ctx context.Context) (uint64, error) {
	if err := r.ensureSDK(); err != nil {
		return 0, err
	}
	return uint64(r.slabSize), nil
}

// SharedObject would return the object's slabs and unencrypted data key for
// direct network retrieval. The forked SDK exposes neither outside its native
// library, so this method returns an error instead of partial data.
func (r *RenterService) SharedObject(ctx context.Context, bucket string, fileName string) (*core.SharedObject, *models.RenterObject, error) {
	_, span := core.TraceMethod(ctx, "RenterService.SharedObject")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.bucket", bucket),
		attribute.String("renter.objectKey", fileName),
	)

	if err := r.ensureSDK(); err != nil {
		return nil, nil, err
	}

	siaObj, err := r.findSiaObject(ctx, bucket, fileName)
	if err != nil {
		return nil, nil, err
	}
	if siaObj == nil {
		return nil, nil, core.ErrUploadNotFound
	}
	if siaObj.Status != models.RenterObjectStatusUploaded {
		return nil, siaObj, fmt.Errorf("object %q is not uploaded (status: %s)", fileName, siaObj.Status)
	}

	return nil, siaObj, fmt.Errorf("shared object access is unavailable: the siastorage SDK does not expose the object's slab layout or unencrypted data key")
}

// SpaceProvisionStats reports the outcome of ProvisionAllSpaces.
type SpaceProvisionStats struct {
	Ensured int // (user, protocol) pairs whose space is registered after the pass
	Failed  int // pairs where provisioning or lookup failed (logged, not fatal)
}

// ProvisionAllSpaces ensures a space for every (user, protocol) pair that already
// has an upload row. Per-pair failures are logged and counted, never fatal; re-runs
// are cheap idempotent EnsureSpace lookups.
func (r *RenterService) ProvisionAllSpaces(ctx context.Context) (SpaceProvisionStats, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.ProvisionAllSpaces")
	defer span.End()
	if err := r.ensureSDK(); err != nil {
		return SpaceProvisionStats{}, err
	}

	type uploadPair struct {
		UserID   uint
		Protocol string
	}

	var pairs []uploadPair
	if err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Model(&models.Upload{}).
			Select("DISTINCT user_id, protocol").
			Where("user_id > 0 AND protocol <> ''").
			Find(&pairs)
	}); err != nil {
		return SpaceProvisionStats{}, fmt.Errorf("failed to enumerate upload pairs: %w", err)
	}

	stats := SpaceProvisionStats{}
	for _, pair := range pairs {
		if _, err := r.EnsureSpace(ctx, pair.UserID, pair.Protocol); err != nil {
			stats.Failed++
			r.Logger().Warn("eager space provisioning failed",
				zap.Uint("userID", pair.UserID),
				zap.String("protocol", pair.Protocol),
				zap.Error(err))
			continue
		}
		stats.Ensured++
	}
	return stats, nil
}

// ObjectMigrationStats reports the outcome of MigrateObjectsToSpaces.
type ObjectMigrationStats struct {
	Total              int // upload rows walked
	Migrated           int // objects pinned into the owner's space during this run
	SkippedInSpace     int // objects already present in the owner's space (idempotent re-run)
	ReuploadCandidates int // uploaded rows with empty sealed_data — cannot be reconstructed; need re-upload
	Unattributable     int // rows without user provenance, unknown protocol, or undecodable hash
	Errors             int // per-row failures (logged; the run continues)
}

// errUnattributable marks upload rows that cannot be attributed to any user's
// space (no provenance, unregistered protocol, undecodable hash).
var errUnattributable = errors.New("upload row cannot be attributed to a user space")

// MigrateObjectsToSpaces walks uploads rows and re-pins each object into its owner's
// space (key via EncodeFileName(hash), data reconstructed from SealedData). Account-
// side copies are retained deliberately: read/delete fallbacks still reference them.
func (r *RenterService) MigrateObjectsToSpaces(ctx context.Context) (ObjectMigrationStats, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.MigrateObjectsToSpaces")
	defer span.End()
	if err := r.ensureSDK(); err != nil {
		return ObjectMigrationStats{}, err
	}

	const batchSize = 500
	stats := ObjectMigrationStats{}
	var lastID uint
	for {
		var batch []models.Upload
		if err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
			return db.WithContext(ctx).Where("id > ?", lastID).Order("id ASC").Limit(batchSize).Find(&batch)
		}); err != nil {
			return stats, fmt.Errorf("failed to walk uploads: %w", err)
		}
		if len(batch) == 0 {
			break
		}
		for i := range batch {
			upload := batch[i]
			lastID = upload.ID
			stats.Total++
			if err := r.migrateUploadToSpace(ctx, &upload, &stats); err != nil {
				if errors.Is(err, errUnattributable) {
					stats.Unattributable++
					r.Logger().Warn("upload row cannot be attributed to a user space; skipped",
						zap.Uint("upload_id", upload.ID),
						zap.String("protocol", upload.Protocol))
					continue
				}
				stats.Errors++
				r.Logger().Warn("space migration failed for upload",
					zap.Uint("upload_id", upload.ID),
					zap.String("protocol", upload.Protocol),
					zap.Error(err))
			}
		}
		if len(batch) < batchSize {
			break
		}
	}
	return stats, nil
}

// migrateUploadToSpace migrates a single uploads row into its owner's space.
func (r *RenterService) migrateUploadToSpace(ctx context.Context, upload *models.Upload, stats *ObjectMigrationStats) error {
	if upload.UserID == 0 {
		return fmt.Errorf("%w: no user provenance", errUnattributable)
	}
	sproto := core.GetProtocol(upload.Protocol)
	if sproto == nil {
		return fmt.Errorf("%w: protocol %q is not registered", errUnattributable, upload.Protocol)
	}
	storageProto, ok := sproto.(core.StorageProtocol)
	if !ok {
		return fmt.Errorf("%w: protocol %q does not implement core.StorageProtocol", errUnattributable, upload.Protocol)
	}

	storageHash := core.NewStorageHashFromMultihash(upload.Hash, upload.CIDType, nil)
	if storageHash == nil {
		return fmt.Errorf("%w: hash is not a valid multihash", errUnattributable)
	}
	objectKey := storageProto.EncodeFileName(storageHash)

	var siaObj models.RenterObject
	err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Where("protocol = ? AND object_key = ?", upload.Protocol, objectKey).First(&siaObj)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			r.Logger().Debug("no renter_objects row for upload; skipped",
				zap.Uint("upload_id", upload.ID),
				zap.String("protocol", upload.Protocol),
				zap.String("object_key", objectKey))
			return nil
		}
		return fmt.Errorf("failed to look up renter_objects row: %w", err)
	}

	if siaObj.Status != models.RenterObjectStatusUploaded {
		r.Logger().Debug("renter_objects row is not uploaded; left to the packing loop",
			zap.Uint("upload_id", upload.ID),
			zap.String("status", string(siaObj.Status)))
		return nil
	}

	if len(siaObj.SealedData) == 0 {
		stats.ReuploadCandidates++
		r.Logger().Warn("renter_objects row has empty sealed_data; counted as re-upload candidate",
			zap.Uint("upload_id", upload.ID),
			zap.String("object_key", objectKey))
		return nil
	}

	var sealed sdk.SealedObject
	if err := json.Unmarshal(siaObj.SealedData, &sealed); err != nil {
		return fmt.Errorf("failed to unmarshal sealed_data: %w", err)
	}
	obj, err := r.sdk.UnsealObject(sealed)
	if err != nil {
		return fmt.Errorf("failed to reconstruct object from sealed data: %w", err)
	}

	space, err := r.EnsureSpace(ctx, upload.UserID, upload.Protocol)
	if err != nil {
		return fmt.Errorf("failed to ensure space: %w", err)
	}
	seed, err := decodeSpaceSeed(space)
	if err != nil {
		return err
	}
	handle, err := r.sdk.SharedSpace(ctx, seed)
	if err != nil {
		return fmt.Errorf("failed to open space handle: %w", err)
	}

	// Idempotency: skip objects already pinned in the space. A failed lookup is
	// treated as "not present" and pinning proceeds (the fork upserts on
	// replace, so a redundant pin is harmless).
	if _, err := handle.Object(ctx, obj.ID()); err == nil {
		stats.SkippedInSpace++
		return nil
	}
	if err := handle.PinObject(ctx, obj); err != nil {
		return fmt.Errorf("failed to pin object into space: %w", err)
	}
	stats.Migrated++
	r.Logger().Debug("migrated object into owner's space",
		zap.Uint("upload_id", upload.ID),
		zap.Uint("userID", upload.UserID),
		zap.String("protocol", upload.Protocol),
		zap.String("siaObjectID", siaObj.SiaObjectID))
	return nil
}

// importableSealedObject reports obj's sealed record when it can be reconstructed for
// import: uploaded status with a payload that parses. A corrupt payload reports false so
// callers fall back to upload; ObjectStored shares it, so its verdict cannot drift.
func importableSealedObject(obj *models.RenterObject) (sdk.SealedObject, bool) {
	if obj == nil || obj.Status != models.RenterObjectStatusUploaded || len(obj.SealedData) == 0 {
		return sdk.SealedObject{}, false
	}
	var sealed sdk.SealedObject
	if err := json.Unmarshal(obj.SealedData, &sealed); err != nil {
		return sdk.SealedObject{}, false
	}
	return sealed, true
}

// ImportObjectToSpace pins a stored object into userID's space from its sealed record,
// reconstructed with the app key. It moves no bytes and deletes nothing; the row is read-only.
// A missing row fails closed: reconstruction is schema-impossible today (sealed data lives
// only on the row, deletes hard-delete it), and carrying sealed bytes on the call would need
// a core interface extension.
func (r *RenterService) ImportObjectToSpace(ctx context.Context, userID uint, protocol string, objectKey []byte) error {
	ctx, span := core.TraceMethod(ctx, "RenterService.ImportObjectToSpace")
	defer span.End()
	span.SetAttributes(
		attribute.Int64("renter.userID", int64(userID)),
		attribute.String("renter.protocol", protocol),
		attribute.String("renter.objectKey", string(objectKey)),
	)
	if err := r.ensureSDK(); err != nil {
		return err
	}
	if userID == 0 {
		return core.ErrUploadUserRequired
	}

	siaObj, err := r.findSiaObject(ctx, protocol, string(objectKey))
	if err != nil {
		return fmt.Errorf("failed to look up renter_objects row: %w", err)
	}
	if siaObj == nil {
		return core.NewRenterError(core.ErrKeyRenterObjectNotImportable,
			fmt.Errorf("no renter_objects row for protocol %q object key %q", protocol, string(objectKey)))
	}
	sealed, importable := importableSealedObject(siaObj)
	if !importable {
		return core.NewRenterError(core.ErrKeyRenterObjectNotImportable,
			fmt.Errorf("renter_objects row for protocol %q object key %q is not importable (status %q, sealed_data %d bytes)",
				protocol, string(objectKey), siaObj.Status, len(siaObj.SealedData)))
	}

	obj, err := r.sdk.UnsealObject(sealed)
	if err != nil {
		return fmt.Errorf("failed to reconstruct object from sealed data: %w", err)
	}

	space, err := r.EnsureSpace(ctx, userID, protocol)
	if err != nil {
		return fmt.Errorf("failed to ensure space: %w", err)
	}
	seed, err := decodeSpaceSeed(space)
	if err != nil {
		return err
	}
	handle, err := r.sdk.SharedSpace(ctx, seed)
	if err != nil {
		return fmt.Errorf("failed to open space handle: %w", err)
	}

	// Idempotency: a space cannot change an existing object's data key
	// (ErrObjectKeyMismatch), so an object already present must not be re-pinned.
	// A failed lookup proceeds to pin, mirroring the migrate path.
	if _, err := handle.Object(ctx, obj.ID()); err == nil {
		r.Logger().Debug("object already in target space; import skipped",
			zap.Uint("userID", userID),
			zap.String("protocol", protocol),
			zap.String("objectKey", string(objectKey)),
		)
		return nil
	}
	if err := handle.PinObject(ctx, obj); err != nil {
		return fmt.Errorf("failed to pin object into space: %w", err)
	}
	r.Logger().Info("imported stored object into user space",
		zap.Uint("userID", userID),
		zap.String("protocol", protocol),
		zap.String("objectKey", string(objectKey)),
	)
	return nil
}

// ObjectStored reports whether (protocol, objectKey) has a sealed record that
// ImportObjectToSpace can reconstruct: uploaded status with non-empty sealed_data.
// Read-only; callers use it to choose upload versus import.
func (r *RenterService) ObjectStored(ctx context.Context, protocol string, objectKey []byte) (bool, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.ObjectStored")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.protocol", protocol),
		attribute.String("renter.objectKey", string(objectKey)),
	)
	if err := r.ensureSDK(); err != nil {
		return false, err
	}
	siaObj, err := r.findSiaObject(ctx, protocol, string(objectKey))
	if err != nil {
		return false, fmt.Errorf("failed to look up renter_objects row: %w", err)
	}
	_, stored := importableSealedObject(siaObj)
	return stored, nil
}

// openUserSpaceHandle resolves userID's space row for protocol and opens its handle. It never
// provisions: no registry row yields (nil, false, nil). Seed decode and handle-open failures
// surface so each caller decides how to report them.
func (r *RenterService) openUserSpaceHandle(ctx context.Context, userID uint, protocol string) (indexd.SpaceHandle, bool, error) {
	space, err := r.findSpaceRow(ctx, userID, protocol) // never provisions
	if err != nil {
		return nil, false, err
	}
	if space == nil {
		return nil, false, nil
	}
	seed, err := decodeSpaceSeed(space)
	if err != nil {
		return nil, false, err
	}
	handle, err := r.sdk.SharedSpace(ctx, seed)
	if err != nil {
		return nil, false, fmt.Errorf("failed to open space handle: %w", err)
	}
	return handle, true, nil
}

// ObjectExistsInSpace reports whether (protocol, objectKey) is already pinned into userID's
// space. Read-only: it resolves the ledger row to its Sia object ID and checks the member
// handle; lookup errors report absent so callers fall back to fetch or import.
func (r *RenterService) ObjectExistsInSpace(ctx context.Context, userID uint, protocol string, objectKey []byte) (bool, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.ObjectExistsInSpace")
	defer span.End()
	span.SetAttributes(
		attribute.Int64("renter.userID", int64(userID)),
		attribute.String("renter.protocol", protocol),
		attribute.String("renter.objectKey", string(objectKey)),
	)
	if err := r.ensureSDK(); err != nil {
		return false, err
	}

	rows, err := r.findSiaObjectsByKeys(ctx, protocol, [][]byte{objectKey})
	if err != nil {
		return false, fmt.Errorf("failed to look up renter_objects row: %w", err)
	}
	siaObj := rows[string(objectKey)]
	if siaObj == nil || siaObj.SiaObjectID == "" {
		// No ledger row, or staged (not pinned anywhere yet): cannot be in a space.
		return false, nil
	}
	idBytes, err := parseSiaObjectID(siaObj.SiaObjectID)
	if err != nil {
		return false, fmt.Errorf("invalid sia object id for %q: %w", string(objectKey), err)
	}

	handle, ok, err := r.openUserSpaceHandle(ctx, userID, protocol)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil // user has no space for this protocol: absent
	}
	return r.spaceObjectPresent(ctx, userID, protocol, objectKey, types.Hash256(idBytes), handle), nil
}

// ObjectsExistInSpace reports which of objectKeys are already pinned into userID's space; the
// result slice parallels objectKeys. Read-only, never provisions: one ledger query and one
// space handle per call; per-key misses and lookup errors report false for that key only.
func (r *RenterService) ObjectsExistInSpace(ctx context.Context, userID uint, protocol string, objectKeys [][]byte) ([]bool, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.ObjectsExistInSpace")
	defer span.End()
	span.SetAttributes(
		attribute.Int64("renter.userID", int64(userID)),
		attribute.String("renter.protocol", protocol),
		attribute.Int("renter.objectCount", len(objectKeys)),
	)

	results := make([]bool, len(objectKeys))
	if len(objectKeys) == 0 {
		// Nothing to check: no ledger, registry, or SDK work for an empty batch.
		return results, nil
	}
	if err := r.ensureSDK(); err != nil {
		return nil, err
	}

	rows, err := r.findSiaObjectsByKeys(ctx, protocol, objectKeys)
	if err != nil {
		return nil, fmt.Errorf("failed to look up renter_objects rows: %w", err)
	}

	handle, ok, err := r.openUserSpaceHandle(ctx, userID, protocol)
	if err != nil {
		return nil, err
	}
	if !ok {
		return results, nil // user has no space for this protocol: all absent
	}

	for i, objectKey := range objectKeys {
		siaObj := rows[string(objectKey)]
		if siaObj == nil || siaObj.SiaObjectID == "" {
			// No ledger row, or staged (not pinned anywhere yet): cannot be in a space.
			continue
		}
		idBytes, err := parseSiaObjectID(siaObj.SiaObjectID)
		if err != nil {
			r.Logger().Debug("invalid sia object id in ledger; skipping key",
				zap.Uint("userID", userID),
				zap.String("protocol", protocol),
				zap.String("objectKey", string(objectKey)),
				zap.Error(err),
			)
			// One corrupt row must not sink the batch; convergence stays best-effort.
			continue
		}
		results[i] = r.spaceObjectPresent(ctx, userID, protocol, objectKey, types.Hash256(idBytes), handle)
	}
	return results, nil
}

// spaceObjectPresent reports whether id is present in the space behind handle. A miss or a
// lookup error logs at Debug and reports absent; only a successful fetch reports present.
func (r *RenterService) spaceObjectPresent(ctx context.Context, userID uint, protocol string, objectKey []byte, id types.Hash256, handle indexd.SpaceHandle) bool {
	if _, err := handle.Object(ctx, id); err != nil {
		r.Logger().Debug("space object lookup miss",
			zap.Uint("userID", userID),
			zap.String("protocol", protocol),
			zap.String("objectKey", string(objectKey)),
			zap.Error(err),
		)
		return false // not found or lookup error: report absent
	}
	return true
}

// Stop shuts down the packing loop and waits for it to exit.
func (r *RenterService) Stop() error {
	indexd.StopPackingLoop(r.packingLoopCancel, r.packingLoopDone, r.Logger())
	if r.syncLoopCancel != nil {
		r.syncLoopCancel()
		if r.syncLoopDone != nil {
			select {
			case <-r.syncLoopDone:
			case <-time.After(10 * time.Second):
				r.Logger().Warn("sealed-data sync loop did not stop within timeout")
			}
		}
	}
	if r.spaceSyncLoopCancel != nil {
		r.spaceSyncLoopCancel()
		if r.spaceSyncLoopDone != nil {
			select {
			case <-r.spaceSyncLoopDone:
			case <-time.After(10 * time.Second):
				r.Logger().Warn("space sealed-data sync loop did not stop within timeout")
			}
		}
	}
	return nil
}

// SyncSpaceSealedData runs one pass over every registry row, syncing each space's feed into
// renter_objects.sealed_data. Exposed for ops and tests; the background loop calls the same pass on
// its interval.
func (r *RenterService) SyncSpaceSealedData(ctx context.Context) error {
	ctx, span := core.TraceMethod(ctx, "RenterService.SyncSpaceSealedData")
	defer span.End()
	if err := r.ensureSDK(); err != nil {
		return err
	}
	return indexd.SyncSpaceSealedData(ctx, indexd.SpaceSyncLoopCfg{
		Component: r,
		Logger:    r.Logger(),
		SDK:       r.sdk,
	})
}

// findSiaObject queries the database for a RenterObject by protocol and object key.
// The unique index idx_renter_object_key is on (Protocol, ObjectKey).
func (r *RenterService) findSiaObject(ctx context.Context, protocol string, fileName string) (*models.RenterObject, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.findSiaObject")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.protocol", protocol),
		attribute.String("renter.objectKey", fileName),
	)
	var siaObj models.RenterObject
	siaObj.Protocol = protocol
	siaObj.ObjectKey = fileName

	if err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Model(&models.RenterObject{}).Where(&siaObj).First(&siaObj)
	}); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}

	return &siaObj, nil
}

// renterKeyLookupChunk bounds how many object keys go into a single IN query so a large key
// slice cannot exceed database placeholder limits.
const renterKeyLookupChunk = 500

// findSiaObjectsByKeys fetches every renter_objects row for (protocol, objectKey), chunking the
// keys so no query exceeds placeholder limits. Rows are keyed by object key; keys without a
// row are absent from the map.
func (r *RenterService) findSiaObjectsByKeys(ctx context.Context, protocol string, objectKeys [][]byte) (map[string]*models.RenterObject, error) {
	ctx, span := core.TraceMethod(ctx, "RenterService.findSiaObjectsByKeys")
	defer span.End()
	span.SetAttributes(
		attribute.String("renter.protocol", protocol),
		attribute.Int("renter.objectCount", len(objectKeys)),
	)
	keys := make([]string, 0, len(objectKeys))
	for _, objectKey := range objectKeys {
		keys = append(keys, string(objectKey))
	}

	var rows []models.RenterObject
	for start := 0; start < len(keys); start += renterKeyLookupChunk {
		end := min(start+renterKeyLookupChunk, len(keys))
		chunk := keys[start:end]
		// Find truncates its destination slice on every call, so each chunk scans into a
		// local slice that is then accumulated into rows.
		var chunkRows []models.RenterObject
		if err := db.RetryableComponentLock(r, func(db *gorm.DB) *gorm.DB {
			return db.WithContext(ctx).Model(&models.RenterObject{}).
				Where("protocol = ? AND object_key IN ?", protocol, chunk).
				Find(&chunkRows)
		}); err != nil {
			return nil, err
		}
		rows = append(rows, chunkRows...)
	}

	byKey := make(map[string]*models.RenterObject, len(rows))
	for i := range rows {
		byKey[rows[i].ObjectKey] = &rows[i]
	}
	return byKey, nil
}

// parseSiaObjectID parses a hex-encoded types.Hash256 string.
func parseSiaObjectID(idHex string) ([32]byte, error) {
	var id [32]byte
	n, err := hex.Decode(id[:], []byte(idHex))
	if err != nil {
		return id, fmt.Errorf("invalid hex: %w", err)
	}
	if n != 32 {
		return id, fmt.Errorf("expected 32 bytes, got %d", n)
	}
	return id, nil
}
