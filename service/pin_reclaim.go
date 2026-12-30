package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/samber/lo"
	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/event"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ core.Cronable = (*PinServiceDefault)(nil)

const (
	// ReclaimOrphanedUploadsJobType is the cron job type for the global-zero orphan
	// storage reclaim job. It is a core-namespace job owned by PinService.
	ReclaimOrphanedUploadsJobType = "core.pin.reclaim_orphans"

	// reclaimSweepBatchSize caps how many active, zero-pin uploads one pass considers.
	reclaimSweepBatchSize = 500

	// reclaimRedriveBatchSize caps byte-deletion attempts per redrive pass and doubles as
	// the scan page size. Resolved tombstones are scanned but never consume the cap, so
	// pending deletions cannot starve behind resolved-row volume; oldest-first ordering
	// keeps the backlog FIFO instead of starving behind newer churn.
	reclaimRedriveBatchSize = 200

	// reclaimRedriveWindow bounds pass 2 to recently tombstoned uploads so the daily drain
	// stays O(window) instead of O(all-time) — tombstone rows are never hard-deleted. A
	// deletion still pending past the window is abandoned — not redriven, counted, logged.
	reclaimRedriveWindow = 30 * 24 * time.Hour

	// reclaimProbeBudget bounds one abandonment-probe drain to four scan pages. Tombstones
	// never leave the candidate set, so the probe resumes from a keyset cursor; sets within
	// budget drain fully every run, larger ones rotate across runs without going blind.
	reclaimProbeBudget = 4 * reclaimRedriveBatchSize
)

// ReclaimReport summarizes one reclaim run; failed operations converge on later runs through
// the redrive pass while the tombstone stays within reclaimRedriveWindow. A deletion still
// pending past that window is abandoned: counted in Abandoned, logged per upload, never retried.
type ReclaimReport struct {
	OrphansScanned   int // active uploads with zero pins considered in pass 1
	Tombstoned       int // upload rows tombstoned by this run (winner-takes-all)
	BytesDeleted     int // storage records/bytes deleted by this run (pass 1 + redrive)
	Skipped          int // candidates deliberately left untouched (unresolvable key or lost CAS race); errored candidates count in Failed instead
	RedriveAttempted int // byte-deletion attempts made by the redrive pass (resolved/refused rows and pre-delete failures do not count)
	RestoreRefused   int // active-twin restore refusals this run (attempts, not distinct uploads); pins survive, bytes stay
	Failed           int // operations that errored this run (event fires and redrive restore failures are logged, not counted)
	Abandoned        int // old tombstones that still have stored bytes; exact per run unless the backlog exceeds reclaimProbeBudget, then a lower bound
}

// reclaimScheduleDef builds the daily 04:00 UTC schedule. The registry consumes only the
// hour/minute/second of AtTime, so the parsed date is irrelevant.
func reclaimScheduleDef() *core.CronScheduleDefinition {
	attime, err := time.Parse(time.Kitchen, "04:00AM")
	if err != nil {
		// Parsing a constant Kitchen string cannot fail; defensive fallback only.
		attime = time.Date(2000, 1, 1, 4, 0, 0, 0, time.UTC)
	}
	return &core.CronScheduleDefinition{
		Type:   core.CronScheduleTypeDaily,
		AtTime: attime,
	}
}

// ReclaimOrphanedUploadsJob reclaims orphan storage: upload rows with zero active pins
// anywhere are tombstoned and their bytes deleted through the renter path. Safe under
// repeated or overlapping runs: CAS/RowsAffected guards make runs converge, never double-delete.
type ReclaimOrphanedUploadsJob struct {
	*core.BaseCronJob
	pinService *PinServiceDefault
}

// NewReclaimOrphanedUploadsJob constructs the reclaim job bound to a PinService.
func NewReclaimOrphanedUploadsJob(pinService *PinServiceDefault) *ReclaimOrphanedUploadsJob {
	return &ReclaimOrphanedUploadsJob{
		BaseCronJob: core.NewBaseCronJob(
			uuid.New(),
			core.JobOriginCore,
			core.GetCronJobSourceID(ReclaimOrphanedUploadsJobType),
			"Reclaim Orphaned Uploads",
			reclaimScheduleDef(),
			nil,
		),
		pinService: pinService,
	}
}

// Run executes one reclaim pass. Errors from individual candidates are aggregated so
// the cron retry machinery re-runs the (idempotent) job and converges.
func (j *ReclaimOrphanedUploadsJob) Run(ctx core.Context, eventCtx context.Context) error {
	report, err := j.pinService.ReclaimOrphanedUploads(eventCtx)
	ctx.Logger().Info("orphan reclaim run complete",
		zap.Int("orphans_scanned", report.OrphansScanned),
		zap.Int("tombstoned", report.Tombstoned),
		zap.Int("bytes_deleted", report.BytesDeleted),
		zap.Int("skipped", report.Skipped),
		zap.Int("redrive_attempted", report.RedriveAttempted),
		zap.Int("restore_refused", report.RestoreRefused),
		zap.Int("failed", report.Failed),
		zap.Int("abandoned", report.Abandoned),
		zap.Error(err))
	return err
}

// RegisterTasks registers the reclaim job type with the cron service. The entity must also be
// registered via CronService.RegisterEntity (done in NewPinService) or Start never calls this
// method; a non-nil schedule makes RegisterJobType persist and enqueue the canonical job.
func (p *PinServiceDefault) RegisterTasks(ctx context.Context, crn core.CronService) error {
	ctx, span := core.TraceMethod(ctx, "PinServiceDefault.RegisterTasks")
	defer span.End()

	err := crn.RegisterJobType(ctx, ReclaimOrphanedUploadsJobType, func() (core.CronJob, error) {
		return NewReclaimOrphanedUploadsJob(p), nil
	}, reclaimScheduleDef())
	if err != nil {
		return fmt.Errorf("failed to register orphan reclaim job type: %w", err)
	}

	return nil
}

// ScheduleJobs materializes the reclaim job from its registered factory.
func (p *PinServiceDefault) ScheduleJobs(ctx context.Context, crn core.CronService) error {
	ctx, span := core.TraceMethod(ctx, "PinServiceDefault.ScheduleJobs")
	defer span.End()

	_, err := crn.JobFactory().CreateJob(ctx, ReclaimOrphanedUploadsJobType)
	if err != nil {
		return fmt.Errorf("failed to create orphan reclaim job: %w", err)
	}

	return nil
}

// reclaimRunError joins a pass-level failure with the run's accumulated candidate failures so
// one surfaced error carries both.
func reclaimRunError(what string, err error, failures []error) error {
	return errors.Join(fmt.Errorf("%s: %w", what, err), errors.Join(failures...))
}

// ReclaimOrphanedUploads runs one global-zero reclaim pass in two phases. Pass 1 sweeps active
// uploads with zero pins anywhere, tombstoning each via a winner-takes-all CAS that re-counts
// pins inside the tx, then deletes bytes through the renter path after verifying the global
// storage record. Pass 2 redrives pending deletions on recent tombstones (oldest first). Both
// paths refuse to delete bytes owned by another active upload of the same content; one verified
// delete per (protocol, object_key) covers every storage tier sharing it.
func (p *PinServiceDefault) ReclaimOrphanedUploads(ctx context.Context) (ReclaimReport, error) {
	ctx, span := core.TraceMethod(ctx, "PinServiceDefault.ReclaimOrphanedUploads")
	defer span.End()

	var report ReclaimReport
	var failures []error

	// Byte deletion requires the renter service; without it no candidate may be
	// mutated, so abort the whole run instead of stranding tombstones.
	renter := core.GetServiceOptional[core.RenterService](p.Context(), core.RENTER_SERVICE)
	if renter == nil {
		return report, errors.New("reclaim requires the renter service; aborting without mutations")
	}

	// Pass 1: sweep active uploads with zero pins, oldest first. Permanently unresolvable rows
	// hold the batch head and can starve newer orphans once reclaimSweepBatchSize of them
	// accumulate. The daily skipped counter keeps a persistent stall observable (follow-up).
	var orphans []models.Upload
	err := db.RetryableComponentLock(p, func(tx *gorm.DB) *gorm.DB {
		return tx.WithContext(ctx).Raw(
			`SELECT u.* FROM uploads u
			 LEFT JOIN pins ref ON ref.upload_id = u.id AND ref.deleted_at IS NULL
			 WHERE ref.id IS NULL AND u.deleted_at IS NULL
			 ORDER BY u.id ASC
			 LIMIT ?`, reclaimSweepBatchSize,
		).Scan(&orphans)
	})
	if err != nil {
		return report, fmt.Errorf("failed to scan orphaned uploads: %w", err)
	}
	report.OrphansScanned = len(orphans)

	for i := range orphans {
		upload := &orphans[i]
		won, deleted, ferr := p.reclaimOrphan(ctx, renter, upload, &report)
		// Accounting is independent of the win/lose branch: winning the tombstone but
		// failing the byte delete still counts as a failed operation.
		if won {
			report.Tombstoned++
			if deleted {
				report.BytesDeleted++
			}
		} else if ferr == nil {
			report.Skipped++
		}
		if ferr != nil {
			report.Failed++
			failures = append(failures, ferr)
			p.Logger().Warn("orphan reclaim candidate failed",
				zap.Uint("upload_id", upload.ID),
				zap.String("protocol", upload.Protocol),
				zap.Error(ferr))
		}
	}

	// Pass 2: redrive pending byte deletions on recent tombstones. Tombstone rows are never
	// hard-deleted, so resolved rows would fill the batch and starve pending deletions; pages
	// drain the window and only real attempts count toward reclaimRedriveBatchSize. The cursor
	// is a (deleted_at, id) keyset, not OFFSET: processing can clear deleted_at on scanned rows
	// (pins appeared), which would shift an OFFSET window past still-pending tombstones.

	windowStart := time.Now().Add(-reclaimRedriveWindow)
	var after *models.Upload
	for report.RedriveAttempted < reclaimRedriveBatchSize {
		var tombstoned []models.Upload
		err = db.RetryableComponentLock(p, func(tx *gorm.DB) *gorm.DB {
			query := tx.WithContext(ctx).Unscoped().
				Where("deleted_at IS NOT NULL AND deleted_at >= ?", windowStart)
			if after != nil {
				query = query.Where("(deleted_at > ? OR (deleted_at = ? AND id > ?))",
					after.DeletedAt, after.DeletedAt, after.ID)
			}
			return query.Order("deleted_at ASC").
				Order("id ASC").
				Limit(reclaimRedriveBatchSize).
				Find(&tombstoned)
		})
		if err != nil {
			return report, reclaimRunError("failed to scan tombstoned uploads for redrive", err, failures)
		}
		if len(tombstoned) == 0 {
			break
		}

		skips, err := p.classifyRedrivePage(ctx, tombstoned)
		if err != nil {
			return report, reclaimRunError("failed to classify redrive page", err, failures)
		}

		for i := range tombstoned {
			if report.RedriveAttempted >= reclaimRedriveBatchSize {
				break
			}
			upload := &tombstoned[i]
			// Skipped rows are not re-checked for new pins within this run: a pin appearing after
			// the page's bulk count is restored on the next run, not this one.
			if skip, ok := skips[upload.ID]; ok {
				skip.log(p.Logger(), upload)
				continue
			}
			attempted, deleted, ferr := p.redriveTombstonedBytes(ctx, renter, upload, &report)
			if deleted {
				report.BytesDeleted++
			}
			if ferr != nil {
				report.Failed++
				failures = append(failures, ferr)
				p.Logger().Warn("tombstoned upload byte-deletion redrive failed",
					zap.Uint("upload_id", upload.ID),
					zap.String("protocol", upload.Protocol),
					zap.Error(ferr))
			}
			if attempted {
				report.RedriveAttempted++
			}
		}
		if report.RedriveAttempted >= reclaimRedriveBatchSize || len(tombstoned) < reclaimRedriveBatchSize {
			break
		}
		after = &tombstoned[len(tombstoned)-1]
	}

	if err := p.probeAbandonedTombstones(ctx, windowStart, &report); err != nil {
		return report, reclaimRunError("failed to probe abandoned tombstones", err, failures)
	}

	if len(failures) > 0 {
		return report, fmt.Errorf("reclaim run completed with %d failed operations: %w", len(failures), errors.Join(failures...))
	}

	return report, nil
}

// reclaimOrphan reclaims one active zero-pin candidate and returns (wonTombstone, bytesDeleted,
// err). wonTombstone=false with nil error means deliberately skipped (unresolvable key or lost
// CAS race); wonTombstone=true means the CAS flipped deleted_at regardless of byte outcome.
// non-nil error means retry.
func (p *PinServiceDefault) reclaimOrphan(ctx context.Context, renter core.RenterService, upload *models.Upload, report *ReclaimReport) (bool, bool, error) {
	logger := p.Logger()

	sproto, objectKey, ok := p.resolveStorageKey(upload)
	if !ok {
		// Never guess a storage key: skip the row entirely so it stays visible.
		logger.Warn("skipping orphan upload with unresolvable storage key",
			zap.Uint("upload_id", upload.ID),
			zap.String("protocol", upload.Protocol))
		return false, false, nil
	}

	won, err := p.tombstoneOrphanCAS(ctx, upload.ID)
	if err != nil {
		return false, false, fmt.Errorf("failed to tombstone upload %d: %w", upload.ID, err)
	}
	if !won {
		logger.Debug("orphan upload no longer reclaimable (referenced or already reclaimed)",
			zap.Uint("upload_id", upload.ID))
		return false, false, nil
	}

	// A pin committed inside the CAS's non-locking count window would otherwise be deleted
	// by this same call (pass 1 never routes through redrive). Re-check before any delete and
	// restore visibility if pins appeared, so the row cannot stay hidden while pinned.
	pinCount, err := p.hasActivePins(ctx, upload.ID)
	if err != nil {
		return true, false, err
	}
	if pinCount > 0 {
		logger.Error("reclaimed upload gained active pins; restoring visibility without deleting bytes",
			zap.Uint("upload_id", upload.ID),
			zap.Int64("active_pins", pinCount))
		refused, rerr := p.restoreTombstonedIfPinned(ctx, upload.ID)
		switch {
		case refused:
			report.RestoreRefused++
			logger.Error("visibility restore refused by active twin; row stays tombstoned until the twin's lifecycle ends",
				zap.Uint("upload_id", upload.ID),
				zap.Error(rerr))
		case rerr != nil:
			// A genuine restore failure is an operation that errored: surface it so Failed
			// and cron retry reflect it. The nightly redrive re-attempts regardless.
			return true, false, rerr
		}
		// The CAS already flipped deleted_at, so this is a won row, not a skipped one —
		// bytes simply were not deleted (and visibility may have been restored above).
		return true, false, nil
	}

	_, deleted, err := p.deleteArtifactBytes(ctx, renter, upload, sproto, objectKey)
	if err != nil {
		return true, false, err
	}
	return true, deleted, nil
}

// resolveStorageKey maps an upload row to its protocol and encoded object key, mirroring the
// resolution RenterService.migrateUploadToSpace uses. ok=false when the protocol is
// unknown/non-storage or the hash does not decode; callers must skip such rows, never guess.
func (p *PinServiceDefault) resolveStorageKey(upload *models.Upload) (core.StorageProtocol, string, bool) {
	proto := core.GetProtocol(upload.Protocol)
	if proto == nil {
		return nil, "", false
	}
	sproto, ok := proto.(core.StorageProtocol)
	if !ok {
		return nil, "", false
	}
	storageHash := core.NewStorageHashFromMultihash(upload.Hash, upload.CIDType, nil)
	if storageHash == nil {
		return nil, "", false
	}
	return sproto, sproto.EncodeFileName(storageHash), true
}

// tombstoneOrphanCAS performs the winner-takes-all tombstone: inside one transaction it
// re-counts active pins (the reference authority) and soft-deletes the row only if still zero
// and active; RowsAffected is the CAS guard, so overlapping runs converge with one winner.
func (p *PinServiceDefault) tombstoneOrphanCAS(ctx context.Context, uploadID uint) (bool, error) {
	won := false
	err := db.RetryableComponentTransaction(p, ctx, func(tx *gorm.DB) *gorm.DB {
		// Non-locking count: under MySQL REPEATABLE READ a pin committed between this count
		// and the DELETE below leaves a tombstoned upload carrying an active pin. Every byte
		// delete re-checks pins first, so such rows keep their bytes; hardening tracked.
		var pinCount int64
		if err := tx.Model(&models.Pin{}).
			Where("upload_id = ? AND deleted_at IS NULL", uploadID).
			Count(&pinCount).Error; err != nil {
			tx.AddError(err)
			return tx
		}
		if pinCount > 0 {
			return tx // a pin appeared concurrently; leave the upload alone
		}

		var current models.Upload
		if err := tx.First(&current, uploadID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return tx // already tombstoned by a concurrent run
			}
			tx.AddError(err)
			return tx
		}

		// GORM soft-delete adds "deleted_at IS NULL" to the WHERE clause, so
		// RowsAffected == 1 only for the run that actually flips the row.
		res := tx.Delete(&current)
		if res.Error != nil {
			tx.AddError(res.Error)
			return tx
		}
		won = res.RowsAffected == 1
		return tx
	})
	if err != nil {
		return false, err
	}
	return won, nil
}

// deleteArtifactBytes verifies the global storage record before the irreversible byte delete,
// then routes it through the renter service; true means a deletion was performed. A missing
// record leaves nothing portal-side to reclaim — though the renter deletes its record before
// backing bytes and only warns on failure, so redrive cannot re-surface those leaks. An
// unsettled record defers to a later pass rather than racing in-flight work. The delete is
// idempotent: renter.go treats missing as already-deleted, CAS-transitions to deleting, hard-deletes.
func (p *PinServiceDefault) deleteArtifactBytes(ctx context.Context, renter core.RenterService, upload *models.Upload, sproto core.StorageProtocol, objectKey string) (bool, bool, error) {
	logger := p.Logger()

	var record models.RenterObject
	var otherOwners int64
	var recordMissing, ownerCheckFailed bool
	// The guard reads run as autocommit statements grouped by retry, not one snapshot; the byte
	// delete happens after this block anyway, so final safety is the renter's FSM CAS, not read
	// consistency here.
	err := db.RetryableComponentLock(p, func(tx *gorm.DB) *gorm.DB {
		// Reset per attempt: RetryOnLock may re-run the callback after a lock error.
		recordMissing, ownerCheckFailed = false, false
		// Session clone: AddError mutates its receiver, and RetryOnLock passes the
		// component's shared handle (same discipline as restoreTombstonedIfPinned).
		txn := tx.Session(&gorm.Session{NewDB: true}).WithContext(ctx)
		if ferr := txn.Where("protocol = ? AND object_key = ?", upload.Protocol, objectKey).
			First(&record).Error; ferr != nil {
			recordMissing = errors.Is(ferr, gorm.ErrRecordNotFound)
			if !recordMissing {
				txn.AddError(ferr)
			}
			return txn
		}
		if record.Status != models.RenterObjectStatusUploaded {
			return txn // unsettled record: defer to a later run without counting owners
		}
		// Ownership guard: the record may now belong to a different upload of the same content — a
		// re-upload after reclaim recreates or shares it (the unique index covers only active rows).
		// Never delete bytes another row still owns: an ACTIVE sharer owns them outright, and a
		// tombstoned sharer with an active pin keeps its content alive until that pin is released.
		// The check sits immediately before the delete to keep the race window small. It cannot be
		// made airtight without coordinating with the renter store path, which is out of scope here.
		if cerr := txn.Model(&models.Upload{}).Unscoped().
			Where("protocol = ? AND hash = ? AND id <> ?", upload.Protocol, upload.Hash, upload.ID).
			Where("(deleted_at IS NULL OR EXISTS (SELECT 1 FROM pins p " +
				"WHERE p.upload_id = uploads.id AND p.deleted_at IS NULL))").
			Count(&otherOwners).Error; cerr != nil {
			ownerCheckFailed = true
			txn.AddError(cerr)
		}
		return txn
	})
	if recordMissing {
		logger.Debug("no storage record for orphan upload; nothing stored to reclaim",
			zap.Uint("upload_id", upload.ID),
			zap.String("protocol", upload.Protocol),
			zap.String("object_key", objectKey))
		return false, false, nil
	}
	if err != nil {
		if ownerCheckFailed {
			return false, false, fmt.Errorf("failed to check other owners of content for upload %d: %w", upload.ID, err)
		}
		return false, false, fmt.Errorf("failed to look up storage record for upload %d: %w", upload.ID, err)
	}
	if record.Status != models.RenterObjectStatusUploaded {
		logger.Warn("storage record not settled; deferring byte deletion to a later run",
			zap.Uint("upload_id", upload.ID),
			zap.String("protocol", upload.Protocol),
			zap.String("object_key", objectKey),
			zap.String("status", string(record.Status)))
		return false, false, nil
	}
	if otherOwners > 0 {
		logger.Debug("storage record still owned or referenced by another upload; leaving bytes alone",
			zap.Uint("upload_id", upload.ID),
			zap.String("protocol", upload.Protocol),
			zap.Int64("other_owners", otherOwners))
		return false, false, nil
	}

	if err := renter.DeleteObjectForUser(ctx, upload.UserID, sproto.Name(), objectKey); err != nil {
		return true, false, fmt.Errorf("failed to delete stored bytes for upload %d: %w", upload.ID, err)
	}

	// Observability only: fired once the renter delete succeeds, so listeners may treat the CID
	// as reclaimed. Preserved or deferred rows never reach this point, and the record row is gone
	// before backing bytes, so a later pass finds no record and cannot re-fire.
	if ferr := core.Fire(p.Context(), event.EVENT_UPLOAD_RECLAIMED,
		event.NewUploadReclaimedEvent(ctx, upload.ID, upload.Protocol, upload.Hash)); ferr != nil {
		logger.Error("failed to fire upload.reclaimed event",
			zap.Uint("upload_id", upload.ID),
			zap.Error(ferr))
	}

	logger.Info("reclaimed orphan upload storage",
		zap.Uint("upload_id", upload.ID),
		zap.String("protocol", upload.Protocol),
		zap.String("object_key", objectKey))
	return true, true, nil
}

// hasActivePins counts active pins referencing an upload — the reference authority, re-checked
// immediately before every irreversible byte delete so a pin committed inside the CAS's
// non-locking count window keeps its bytes.
func (p *PinServiceDefault) hasActivePins(ctx context.Context, uploadID uint) (int64, error) {
	var pinCount int64
	if err := db.RetryableComponentLock(p, func(tx *gorm.DB) *gorm.DB {
		return tx.WithContext(ctx).Model(&models.Pin{}).
			Where("upload_id = ? AND deleted_at IS NULL", uploadID).
			Count(&pinCount)
	}); err != nil {
		return 0, fmt.Errorf("failed to count active pins for upload %d: %w", uploadID, err)
	}
	return pinCount, nil
}

// restoreTombstonedIfPinned clears deleted_at on a tombstoned row carrying active pins: a pin
// committed after the reclaim snapshot must keep the upload visible. Restoring is the safe
// direction — an active row with zero pins is simply re-reclaimed later. It refuses explicitly
// when another active row already owns the same (protocol, hash), which uniqueness forbids.
func (p *PinServiceDefault) restoreTombstonedIfPinned(ctx context.Context, uploadID uint) (bool, error) {
	// refused retains the outcome of the last lock attempt; the twin condition is deterministic
	// within a run, so there is no transient failure mode that would need resetting per retry.
	var refused bool
	err := db.RetryableComponentLock(p, func(tx *gorm.DB) *gorm.DB {
		// RetryOnLock passes the component's shared handle, and AddError mutates its receiver.
		// Work on a session clone so errors added here never leak into later queries.
		txn := tx.Session(&gorm.Session{NewDB: true})
		var pinCount int64
		if err := txn.WithContext(ctx).Model(&models.Pin{}).
			Where("upload_id = ? AND deleted_at IS NULL", uploadID).
			Count(&pinCount).Error; err != nil {
			txn.AddError(err)
			return txn
		}
		if pinCount == 0 {
			return txn
		}
		// Clearing deleted_at recomputes is_active to 1, so restoring over another ACTIVE row of
		// the same (protocol, hash) would trip uk_uploads_protocol_hash_active. Detect that twin
		// first and fail explicitly instead of surfacing a bare duplicate-key error.
		var upload models.Upload
		if err := txn.WithContext(ctx).Model(&models.Upload{}).Unscoped().
			Where("id = ?", uploadID).First(&upload).Error; err != nil {
			txn.AddError(err)
			return txn
		}
		var otherActive int64
		if err := txn.WithContext(ctx).Model(&models.Upload{}).
			Where("protocol = ? AND hash = ? AND id <> ? AND deleted_at IS NULL",
				upload.Protocol, upload.Hash, uploadID).
			Count(&otherActive).Error; err != nil {
			txn.AddError(err)
			return txn
		}
		if otherActive > 0 {
			refused = true
			txn.AddError(fmt.Errorf(
				"cannot restore upload %d: %d active upload(s) already own protocol %q hash %q; "+
					"restoring would violate uk_uploads_protocol_hash_active",
				uploadID, otherActive, upload.Protocol, upload.Hash))
			return txn
		}
		if err := txn.WithContext(ctx).Model(&models.Upload{}).Unscoped().
			Where("id = ? AND deleted_at IS NOT NULL", uploadID).
			Update("deleted_at", nil).Error; err != nil {
			txn.AddError(err)
		}
		return txn
	})
	return refused, err
}

// redriveTombstonedBytes retries the byte deletion for an already-tombstoned upload whose
// first-pass deletion was deferred or failed. It re-verifies zero active pins before touching
// bytes: if a reference appears, bytes survive, visibility is restored, and the anomaly is
// logged.
func (p *PinServiceDefault) redriveTombstonedBytes(ctx context.Context, renter core.RenterService, upload *models.Upload, report *ReclaimReport) (bool, bool, error) {
	logger := p.Logger()

	pinCount, err := p.hasActivePins(ctx, upload.ID)
	if err != nil {
		return false, false, err
	}
	if pinCount > 0 {
		logger.Error("tombstoned upload has active pins; restoring visibility without deleting bytes",
			zap.Uint("upload_id", upload.ID),
			zap.Int64("active_pins", pinCount))
		// RestoreRefused counts attempts per run: a row refused in pass 1 (or an earlier
		// run) can be refused again here, so one upload may appear more than once.
		refused, rerr := p.restoreTombstonedIfPinned(ctx, upload.ID)
		if refused {
			report.RestoreRefused++
			logger.Error("visibility restore refused by active twin; tombstone stays until the twin's lifecycle ends",
				zap.Uint("upload_id", upload.ID),
				zap.Error(rerr))
		} else if rerr != nil {
			// Intentionally uncounted: RedriveAttempted means byte-deletion attempts only,
			// and every nightly run re-attempts this restore within the window, so
			// convergence does not depend on cron retry.
			logger.Error("failed to restore visibility for pinned tombstoned upload",
				zap.Uint("upload_id", upload.ID),
				zap.Error(rerr))
		}
		return false, false, nil
	}

	sproto, objectKey, ok := p.resolveStorageKey(upload)
	if !ok {
		logger.Debug("tombstoned upload has unresolvable storage key; skipping redrive",
			zap.Uint("upload_id", upload.ID),
			zap.String("protocol", upload.Protocol))
		return false, false, nil
	}

	return p.deleteArtifactBytes(ctx, renter, upload, sproto, objectKey)
}

// probeCursor marks where the abandonment probe resumes: the last (deleted_at, id) it scanned.
type probeCursor struct {
	deletedAt gorm.DeletedAt
	id        uint
	set       bool
}

// loadProbeCursor snapshots the resume point under the service mutex so overlapping runs
// never read a half-updated keyset.
func (p *PinServiceDefault) loadProbeCursor() probeCursor {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.probeCursor
}

// saveProbeCursor stores the resume point under the service mutex.
func (p *PinServiceDefault) saveProbeCursor(cursor probeCursor) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.probeCursor = cursor
}

// probeAbandonedTombstones surfaces deletions the redrive window abandons: tombstones older than
// the window are never redriven, so stored bytes behind one would otherwise leave no trace. Rows
// never leave the candidate set once resolved, so a resumable keyset cursor keeps later pages reachable.
func (p *PinServiceDefault) probeAbandonedTombstones(ctx context.Context, windowStart time.Time, report *ReclaimReport) error {
	scanned := 0
	for scanned < reclaimProbeBudget {
		limit := min(reclaimRedriveBatchSize, reclaimProbeBudget-scanned)
		cur := p.loadProbeCursor()
		var old []models.Upload
		err := db.RetryableComponentLock(p, func(tx *gorm.DB) *gorm.DB {
			query := tx.WithContext(ctx).Unscoped().
				Where("deleted_at IS NOT NULL AND deleted_at < ?", windowStart)
			if cur.set {
				query = query.Where("(deleted_at > ? OR (deleted_at = ? AND id > ?))",
					cur.deletedAt, cur.deletedAt, cur.id)
			}
			return query.Order("deleted_at ASC").Order("id ASC").Limit(limit).Find(&old)
		})
		if err != nil {
			return fmt.Errorf("failed to scan tombstones past the redrive window: %w", err)
		}
		if len(old) == 0 {
			p.saveProbeCursor(probeCursor{})
			break
		}

		scan, err := p.scanZeroPinPage(ctx, old)
		if err != nil {
			return err
		}

		for i := range old {
			upload := &old[i]
			objectKey, ok := scan.keyOf[upload.ID]
			if !ok {
				continue
			}
			record, found := scan.records[upload.Protocol][objectKey]
			if !found {
				continue
			}
			report.Abandoned++
			p.Logger().Warn("tombstoned upload past the redrive window still has stored bytes; deletion will not be retried",
				zap.Uint("upload_id", upload.ID),
				zap.String("protocol", upload.Protocol),
				zap.String("object_key", objectKey),
				zap.String("status", string(record.Status)))
		}

		if len(old) < limit {
			p.saveProbeCursor(probeCursor{}) // reached the newest row; next run wraps to the oldest
			break
		}
		last := old[len(old)-1]
		p.saveProbeCursor(probeCursor{set: true, deletedAt: last.DeletedAt, id: last.ID})
		scanned += len(old)
	}
	return nil
}

type redriveSkip struct {
	kind      string
	objectKey string
	status    string
}

const (
	skipUnresolvable = "unresolvable"
	skipResolved     = "resolved"
	skipDeferred     = "deferred"
)

// Log messages and fields mirror the per-row path verbatim; change both copies together.
func (s redriveSkip) log(logger *core.Logger, upload *models.Upload) {
	switch s.kind {
	case skipUnresolvable:
		logger.Debug("tombstoned upload has unresolvable storage key; skipping redrive",
			zap.Uint("upload_id", upload.ID),
			zap.String("protocol", upload.Protocol))
	case skipResolved:
		logger.Debug("no storage record for orphan upload; nothing stored to reclaim",
			zap.Uint("upload_id", upload.ID),
			zap.String("protocol", upload.Protocol),
			zap.String("object_key", s.objectKey))
	case skipDeferred:
		logger.Warn("storage record not settled; deferring byte deletion to a later run",
			zap.Uint("upload_id", upload.ID),
			zap.String("protocol", upload.Protocol),
			zap.String("object_key", s.objectKey),
			zap.String("status", s.status))
	}
}

type pinCountRow struct {
	UploadID uint
	Cnt      int64
}

// Uploads with no active pin row are absent from the result (count zero).
func (p *PinServiceDefault) bulkActivePinCounts(ctx context.Context, ids []uint) (map[uint]int64, error) {
	if len(ids) == 0 {
		return map[uint]int64{}, nil
	}
	var rows []pinCountRow
	if err := db.RetryableComponentLock(p, func(tx *gorm.DB) *gorm.DB {
		return tx.WithContext(ctx).Model(&models.Pin{}).
			Select("upload_id, COUNT(*) AS cnt").
			Where("upload_id IN ? AND deleted_at IS NULL", ids).
			Group("upload_id").
			Scan(&rows)
	}); err != nil {
		return nil, fmt.Errorf("failed to bulk-count active pins: %w", err)
	}
	return lo.SliceToMap(rows, func(row pinCountRow) (uint, int64) { return row.UploadID, row.Cnt }), nil
}

// bulkStorageRecords fetches one query per protocol for its key list. Keys with no row are
// absent from the result; callers treat absence as no stored bytes.
func (p *PinServiceDefault) bulkStorageRecords(ctx context.Context, fetch map[string][]string) (map[string]map[string]models.RenterObject, error) {
	records := make(map[string]map[string]models.RenterObject, len(fetch))
	for protocol, keys := range fetch {
		var found []models.RenterObject
		if err := db.RetryableComponentLock(p, func(tx *gorm.DB) *gorm.DB {
			return tx.WithContext(ctx).
				Where("protocol = ? AND object_key IN ?", protocol, keys).
				Find(&found)
		}); err != nil {
			return nil, fmt.Errorf("failed to bulk-fetch storage records for protocol %q: %w", protocol, err)
		}
		records[protocol] = lo.KeyBy(found, func(record models.RenterObject) string { return record.ObjectKey })
	}
	return records, nil
}

// zeroPinScan is one page's zero-pin view: active pin counts per upload, resolved object keys
// for the zero-pin uploads, and the renter records those keys resolve to.
type zeroPinScan struct {
	pinCounts map[uint]int64
	keyOf     map[uint]string
	records   map[string]map[string]models.RenterObject
}

// scanZeroPinPage resolves which uploads on a page have no active pins anywhere and fetches the
// renter records for their object keys. Rows with live pins or unresolvable storage keys are
// absent from keyOf; callers decide what each absence means.
func (p *PinServiceDefault) scanZeroPinPage(ctx context.Context, page []models.Upload) (zeroPinScan, error) {
	ids := lo.Map(page, func(u models.Upload, _ int) uint { return u.ID })
	pinCounts, err := p.bulkActivePinCounts(ctx, ids)
	if err != nil {
		return zeroPinScan{}, err
	}

	keyOf := make(map[uint]string, len(page))
	fetch := make(map[string][]string, len(page))
	for i := range page {
		upload := &page[i]
		if pinCounts[upload.ID] > 0 {
			continue // a live pin legitimately holds these bytes
		}
		_, objectKey, ok := p.resolveStorageKey(upload)
		if !ok {
			continue
		}
		keyOf[upload.ID] = objectKey
		fetch[upload.Protocol] = append(fetch[upload.Protocol], objectKey)
	}

	records, err := p.bulkStorageRecords(ctx, fetch)
	if err != nil {
		return zeroPinScan{}, err
	}
	return zeroPinScan{pinCounts: pinCounts, keyOf: keyOf, records: records}, nil
}

// classifyRedrivePage decides which tombstones on a page can be skipped without per-row queries.
func (p *PinServiceDefault) classifyRedrivePage(ctx context.Context, page []models.Upload) (map[uint]redriveSkip, error) {
	scan, err := p.scanZeroPinPage(ctx, page)
	if err != nil {
		return nil, err
	}

	skips := make(map[uint]redriveSkip, len(page))
	for i := range page {
		upload := &page[i]
		if scan.pinCounts[upload.ID] > 0 {
			continue // redrive re-checks pins per row; a pinned row is never skipped
		}
		objectKey, hasKey := scan.keyOf[upload.ID]
		if !hasKey {
			skips[upload.ID] = redriveSkip{kind: skipUnresolvable}
			continue
		}
		record, found := scan.records[upload.Protocol][objectKey]
		if !found {
			skips[upload.ID] = redriveSkip{kind: skipResolved, objectKey: objectKey}
			continue
		}
		if record.Status != models.RenterObjectStatusUploaded {
			skips[upload.ID] = redriveSkip{kind: skipDeferred, objectKey: objectKey, status: string(record.Status)}
		}
	}
	return skips, nil
}
