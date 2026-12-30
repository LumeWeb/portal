package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	mh "github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	"go.lumeweb.com/portal/core/testing/mocks"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/service"
)

// Tests for the cron reclaim job's acceptance criteria: (a) unreferenced everywhere ->
// tombstone + byte delete; (b) any pin anywhere -> untouched; (c) failure convergence and
// overlap safety; (d) tombstones never block re-upload. Plus end-to-end cron registration.

const reclaimProtoName = "sia"

// reclaimBatchFill mirrors service.reclaimRedriveBatchSize (unexported) so the
// pass-1 failure-surfacing test can fill the redrive batch.
const reclaimBatchFill = 200

func reclaimTestProtocol(tb coreTesting.TB) *coreTesting.MockProtocol {
	tb.Helper()
	proto := coreTesting.NewMockProtocol(tb, reclaimProtoName)
	proto.EncodeFileNameFunc = func(h core.StorageHash) string {
		return "enc_" + h.Multihash().String()
	}
	core.RegisterProtocol(reclaimProtoName, proto)
	return proto
}

func reclaimTestMultihash(tb coreTesting.TB) mh.Multihash {
	tb.Helper()
	h, err := mh.Sum([]byte("reclaim-test-content"), mh.SHA2_256, -1)
	require.NoError(tb, err)
	return h
}

func reclaimPinService(tb coreTesting.TB, ctx coreTesting.TestContext) *service.PinServiceDefault {
	tb.Helper()
	svc := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
	require.NotNil(tb, svc)
	pin, ok := svc.(*service.PinServiceDefault)
	require.True(tb, ok, "PIN_SERVICE must be the real PinServiceDefault")
	return pin
}

func reclaimPinOpts() []coreTesting.TestContextBuilderOption {
	return []coreTesting.TestContextBuilderOption{
		coreTesting.WithServiceFactory(core.PIN_SERVICE, service.NewPinService),
		// Bare mockery renter mock overrides the permissive default: every
		// DeleteObjectForUser call must be expected, so unexpected calls fail.
		coreTesting.WithMockService(core.RENTER_SERVICE, func(tb coreTesting.TB, _ coreTesting.TestContext) any {
			return mocks.NewMockRenterService(tb)
		}),
	}
}

// activeUploadCount counts uploads visible through GORM's default (non-tombstoned) scope.
func activeUploadCount(tb coreTesting.TB, ctx coreTesting.TestContext) int64 {
	tb.Helper()
	var count int64
	require.NoError(tb, ctx.DB().Model(&models.Upload{}).Count(&count).Error)
	return count
}

// TestReclaimOrphanedUploads_UnreferencedEverywhere covers criterion (a): an upload with zero
// pins anywhere is tombstoned and its bytes deleted through the renter path; a second run is
// a no-op.
func TestReclaimOrphanedUploads_UnreferencedEverywhere(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		user := models.User{Email: "reclaim-a@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		upload := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(upload).Error)

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("ab", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		renter := coreTesting.GetMockRenterService(ctx)
		var deleteCalls int
		renter.On("DeleteObjectForUser", mock.Anything, user.ID, reclaimProtoName, objectKey).
			Return(func(_ context.Context, _ uint, protocol, key string) error {
				deleteCalls++
				// Mimic the real renter (service/renter.go deleteObject): hard-delete
				// the indexer row so any later redrive finds nothing and is a no-op.
				require.NoError(tb, ctx.DB().Unscoped().
					Where("protocol = ? AND object_key = ?", protocol, key).
					Delete(&models.RenterObject{}).Error)
				return nil
			}).Once()

		pin := reclaimPinService(tb, ctx)

		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 1, report.OrphansScanned)
		assert.Equal(tb, 1, report.Tombstoned)
		assert.Equal(tb, 1, report.BytesDeleted)
		assert.Zero(tb, report.Failed)
		assert.Equal(tb, 1, deleteCalls, "renter delete must be called exactly once")

		var unscoped models.Upload
		require.NoError(tb, ctx.DB().Unscoped().First(&unscoped, upload.ID).Error)
		assert.False(tb, unscoped.DeletedAt.Time.IsZero(), "tombstoned row must carry deleted_at")
		assert.Zero(tb, activeUploadCount(tb, ctx), "no active upload rows remain")

		// Second run: the tombstone is skipped by pass 1 and pass 2 finds no storage
		// record left -> nothing is deleted twice.
		report2, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report2.OrphansScanned)
		assert.Zero(tb, report2.Tombstoned)
		assert.Zero(tb, report2.BytesDeleted)
		assert.Zero(tb, report2.RedriveAttempted, "resolved tombstones are scanned but not attempted")
		assert.Zero(tb, report2.Failed)
		assert.Equal(tb, 1, deleteCalls, "second run must not re-delete bytes")

		var final models.Upload
		require.NoError(tb, ctx.DB().Unscoped().First(&final, upload.ID).Error)
		assert.False(tb, final.DeletedAt.Time.IsZero(), "tombstone must persist (never hard-deleted)")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_ReferencedSomewhere covers criterion (b): a pin held by
// ANY user (not just the uploader) keeps the upload and its bytes untouched.
func TestReclaimOrphanedUploads_ReferencedSomewhere(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		owner := models.User{Email: "reclaim-owner@example.com"}
		require.NoError(tb, ctx.DB().Create(&owner).Error)
		other := models.User{Email: "reclaim-other@example.com"}
		require.NoError(tb, ctx.DB().Create(&other).Error)

		upload := &models.Upload{UserID: owner.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(upload).Error)

		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: upload.ID, UserID: other.ID}).Error)

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("cd", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		renter := coreTesting.GetMockRenterService(ctx)
		var deleteCalls int
		renter.On("DeleteObjectForUser", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(func(context.Context, uint, string, string) error {
				deleteCalls++
				return nil
			}).Maybe()

		pin := reclaimPinService(tb, ctx)

		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report.OrphansScanned, "a referenced upload must not be scanned as an orphan")
		assert.Zero(tb, report.Tombstoned)
		assert.Zero(tb, report.BytesDeleted)
		assert.Zero(tb, report.Failed)
		assert.Zero(tb, deleteCalls, "no byte delete may happen while any pin exists")

		var still models.Upload
		require.NoError(tb, ctx.DB().First(&still, upload.ID).Error)
		assert.True(tb, still.DeletedAt.Time.IsZero(), "referenced upload must not be tombstoned")
		assert.EqualValues(tb, 1, activeUploadCount(tb, ctx))

		var pins int64
		require.NoError(tb, ctx.DB().Model(&models.Pin{}).Where("upload_id = ?", upload.ID).Count(&pins).Error)
		assert.EqualValues(tb, 1, pins, "the pin must survive untouched")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_FailureConverges covers criterion (c): when the byte delete fails
// the tombstone stays and later runs redrive to convergence; overlap safety is the CAS guard
// (covered by OverlappingRunsNoDoubleDelete).
func TestReclaimOrphanedUploads_FailureConverges(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		user := models.User{Email: "reclaim-c@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		upload := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(upload).Error)

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("ef", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		// Fail the first two byte-delete attempts (pass 1 of run 1 and its same-run
		// redrive pass), then succeed. The storage record is only removed on success,
		// mirroring the real renter's hard delete.
		renter := coreTesting.GetMockRenterService(ctx)
		var deleteCalls int
		renter.On("DeleteObjectForUser", mock.Anything, user.ID, reclaimProtoName, objectKey).
			Return(func(_ context.Context, _ uint, protocol, key string) error {
				deleteCalls++
				if deleteCalls <= 2 {
					return errors.New("simulated renter delete failure")
				}
				require.NoError(tb, ctx.DB().Unscoped().
					Where("protocol = ? AND object_key = ?", protocol, key).
					Delete(&models.RenterObject{}).Error)
				return nil
			})

		pin := reclaimPinService(tb, ctx)

		// Run 1: tombstone lands, byte delete fails (pass 1 + same-run redrive both
		// error), so the run surfaces an error but converges later.
		report1, err := pin.ReclaimOrphanedUploads(context.Background())
		require.Error(tb, err)
		assert.Equal(tb, 1, report1.Tombstoned)
		assert.Zero(tb, report1.BytesDeleted)
		assert.Equal(tb, 2, report1.Failed, "pass-1 and same-run redrive failures must both count")
		assert.Equal(tb, 1, report1.RedriveAttempted)
		assert.Equal(tb, 2, deleteCalls)

		// Tombstone stays; the storage record is untouched (still uploaded).
		var tombstoned models.Upload
		require.NoError(tb, ctx.DB().Unscoped().First(&tombstoned, upload.ID).Error)
		assert.False(tb, tombstoned.DeletedAt.Time.IsZero())
		var record models.RenterObject
		require.NoError(tb, ctx.DB().Where("object_key = ?", objectKey).First(&record).Error)
		assert.Equal(tb, models.RenterObjectStatusUploaded, record.Status)

		// Run 2: redrive succeeds and the run converges with no failures.
		report2, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report2.Tombstoned, "the tombstone must not be re-processed by pass 1")
		assert.Equal(tb, 1, report2.BytesDeleted)
		assert.Equal(tb, 1, report2.RedriveAttempted)
		assert.Zero(tb, report2.Failed)
		assert.Equal(tb, 3, deleteCalls)

		var records int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.RenterObject{}).
			Where("object_key = ?", objectKey).Count(&records).Error)
		assert.Zero(tb, records, "storage record must be gone after a successful delete")

		// Run 3: fully converged no-op — never deletes again.
		report3, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report3.BytesDeleted)
		assert.Zero(tb, report3.Failed)
		assert.Equal(tb, 3, deleteCalls, "converged runs must not re-delete bytes")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_OverlappingRunsNoDoubleDelete simulates the state an overlapping
// run leaves behind: a row already tombstoned is skipped by pass 1, and with no storage
// record left the redrive pass performs no byte delete.
func TestReclaimOrphanedUploads_OverlappingRunsNoDoubleDelete(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		// Protocol registration is still needed so pass 2 can resolve the storage key.
		reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)

		user := models.User{Email: "reclaim-overlap@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		upload := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(upload).Error)

		// Simulate the concurrent winner: the row is already tombstoned and its
		// storage record was already deleted (nothing stored portal-side anymore).
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			time.Now().UTC(), upload.ID).Error)

		renter := coreTesting.GetMockRenterService(ctx)
		var deleteCalls int
		renter.On("DeleteObjectForUser", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(func(context.Context, uint, string, string) error {
				deleteCalls++
				return nil
			}).Maybe()

		pin := reclaimPinService(tb, ctx)

		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report.OrphansScanned, "a tombstoned row is not an active orphan candidate")
		assert.Zero(tb, report.Tombstoned)
		assert.Zero(tb, report.RedriveAttempted, "resolved tombstones are scanned but not attempted")
		assert.Zero(tb, report.BytesDeleted)
		assert.Zero(tb, deleteCalls, "an already-reclaimed upload must never be deleted twice")

		var row models.Upload
		require.NoError(tb, ctx.DB().Unscoped().First(&row, upload.ID).Error)
		assert.False(tb, row.DeletedAt.Time.IsZero(), "the pre-existing tombstone stays intact")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_RedriveWindowBounds verifies pass 2 only redrives
// RECENT tombstones: a tombstone older than the window is not rescanned, so the
// all-time tombstone set can never crowd out pending work within the batch cap.
func TestReclaimOrphanedUploads_RedriveWindowBounds(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		user := models.User{Email: "reclaim-window@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		upload := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(upload).Error)

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("12", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		// Tombstone it, then age it well past the redrive window.
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			time.Now().UTC().AddDate(0, 0, -40), upload.ID).Error)

		renter := coreTesting.GetMockRenterService(ctx)
		var deleteCalls int
		renter.On("DeleteObjectForUser", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(func(context.Context, uint, string, string) error {
				deleteCalls++
				return nil
			}).Maybe()

		pin := reclaimPinService(tb, ctx)

		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report.Tombstoned)
		assert.Zero(tb, report.BytesDeleted)
		assert.Zero(tb, report.RedriveAttempted, "out-of-window tombstones must not consume the redrive batch")
		assert.Zero(tb, deleteCalls)

		var records int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.RenterObject{}).
			Where("object_key = ?", objectKey).Count(&records).Error)
		assert.EqualValues(tb, 1, records)
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_TombstoneDoesNotBlockReupload covers criterion (d): after
// a tombstone, SaveUpload for the same (protocol, hash) creates a fresh active row
// without colliding with the unique index (tombstoned rows have NULL is_active).
func TestReclaimOrphanedUploads_TombstoneDoesNotBlockReupload(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)

		user := models.User{Email: "reclaim-d@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		upload := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(upload).Error)

		// No storage record: row-only reclaim (tombstone lands, no bytes to delete).
		pin := reclaimPinService(tb, ctx)
		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 1, report.Tombstoned)
		assert.Zero(tb, report.BytesDeleted)

		uploadSvc := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadSvc)

		reuploader := models.User{Email: "reclaim-d2@example.com"}
		require.NoError(tb, ctx.DB().Create(&reuploader).Error)

		fresh := &models.Upload{UserID: reuploader.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, uploadSvc.SaveUpload(context.Background(), fresh),
			"SaveUpload must not collide with the tombstoned row's unique index")
		assert.NotZero(tb, fresh.ID)
		assert.NotEqual(tb, upload.ID, fresh.ID, "a brand-new active row must be created")

		var actives []models.Upload
		require.NoError(tb, ctx.DB().Where("protocol = ? AND hash = ?", reclaimProtoName, hash).Find(&actives).Error)
		require.Len(tb, actives, 1)
		assert.Equal(tb, fresh.ID, actives[0].ID)

		var tombstone models.Upload
		require.NoError(tb, ctx.DB().Unscoped().First(&tombstone, upload.ID).Error)
		assert.False(tb, tombstone.DeletedAt.Time.IsZero(), "the original tombstone must persist")
	}, append(reclaimPinOpts(), coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))...)
}

// TestPinReclaimCronRegistration wires the end-to-end cron path: NewPinService registers the
// entity, CronService.Start persists exactly one job row of type core.pin.reclaim_orphans,
// and ScheduleJobs materializes it from the factory without duplicating.
func TestPinReclaimCronRegistration(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		cronSvc := core.GetService[core.CronService](ctx, core.CRON_SERVICE)
		require.NotNil(tb, cronSvc)

		pin := reclaimPinService(tb, ctx)

		require.NoError(tb, cronSvc.Start(context.Background()))
		defer func() { require.NoError(tb, cronSvc.Stop(context.Background())) }()

		var jobs []models.CronJob
		require.NoError(tb, ctx.DB().Where("job_type = ?", service.ReclaimOrphanedUploadsJobType).Find(&jobs).Error)
		require.Len(tb, jobs, 1, "exactly one reclaim job must be materialized")
		assert.Equal(tb, core.JobOriginCore, jobs[0].Origin)
		assert.Equal(tb, "pin.reclaim_orphans", jobs[0].SourceID)

		job, err := cronSvc.JobFactory().CreateJob(context.Background(), service.ReclaimOrphanedUploadsJobType)
		require.NoError(tb, err)
		reclaimJob, ok := job.(*service.ReclaimOrphanedUploadsJob)
		require.True(tb, ok, "factory must produce *ReclaimOrphanedUploadsJob")
		assert.Equal(tb, service.ReclaimOrphanedUploadsJobType, reclaimJob.Type())
		assert.NotNil(tb, reclaimJob.GetScheduledDefinition())
		assert.Equal(tb, core.CronScheduleTypeDaily, reclaimJob.GetScheduledDefinition().Type)
		assert.Equal(tb, 4, reclaimJob.GetScheduledDefinition().AtTime.Hour())

		require.NoError(tb, pin.ScheduleJobs(context.Background(), cronSvc))
		var count int64
		require.NoError(tb, ctx.DB().Model(&models.CronJob{}).
			Where("job_type = ?", service.ReclaimOrphanedUploadsJobType).Count(&count).Error)
		assert.EqualValues(tb, 1, count, "ScheduleJobs must not materialize a second job")

		err = pin.RegisterTasks(context.Background(), cronSvc)
		require.Error(tb, err)
		assert.Contains(tb, err.Error(), "already registered")
	}, append([]coreTesting.TestContextBuilderOption{
		// Real cron service MUST be registered before the pin service so that
		// NewPinService's startup function finds it and registers the entity on it.
		coreTesting.WithServiceFactory(core.CRON_SERVICE, service.NewCronService),
	}, reclaimPinOpts()...)...)
}

// TestReclaimOrphanedUploads_ActiveSharerProtectsBytes covers the ownership guard: after a
// tombstone, a re-upload of the same content creates an active row that (re)owns the storage
// record; later redrive passes must never delete bytes belonging to the active row.
func TestReclaimOrphanedUploads_ActiveSharerProtectsBytes(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		orphanUser := models.User{Email: "reclaim-sharer-orphan@example.com"}
		require.NoError(tb, ctx.DB().Create(&orphanUser).Error)
		orphan := &models.Upload{UserID: orphanUser.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(orphan).Error)

		// Row-only tombstone: no storage record exists yet, so pass 1 reclaims the row
		// without touching bytes. A tombstone whose delete failed and left the record in
		// place converges onto this same steady state (FailureConverges).
		pin := reclaimPinService(tb, ctx)
		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 1, report.Tombstoned)
		assert.Zero(tb, report.BytesDeleted)

		// Re-upload the same content and pin it: a fresh ACTIVE row now owns the content.
		uploadSvc := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadSvc)
		activeUser := models.User{Email: "reclaim-sharer-active@example.com"}
		require.NoError(tb, ctx.DB().Create(&activeUser).Error)
		active := &models.Upload{UserID: activeUser.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, uploadSvc.SaveUpload(context.Background(), active))

		// The renter store path recreates the record for the shared key (dedup keeps one
		// global record per (protocol, object_key)); simulate it directly.
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("ab", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: active.ID, UserID: activeUser.ID}).Error)

		// Every later run must refuse to delete the bytes the active row owns. No renter
		// expectation is set, so any DeleteObjectForUser call fails the test.
		report2, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report2.BytesDeleted, "bytes owned by an active upload must not be deleted")
		assert.Zero(tb, report2.Failed)

		var records int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.RenterObject{}).
			Where("object_key = ?", objectKey).Count(&records).Error)
		assert.EqualValues(tb, 1, records, "the active row's storage record must survive")

		var activeRow models.Upload
		require.NoError(tb, ctx.DB().First(&activeRow, active.ID).Error)
		assert.True(tb, activeRow.DeletedAt.Time.IsZero(), "the active upload must not be tombstoned")
	}, append(reclaimPinOpts(), coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))...)
}

// TestReclaimOrphanedUploads_ResolvedTombstonesDoNotStarvePendingDeletions proves the drain
// invariant: resolved tombstones are scanned but never consume the attempt cap, so a pending
// deletion is redriven even when reclaimBatchFill older tombstones precede it.
func TestReclaimOrphanedUploads_ResolvedTombstonesDoNotStarvePendingDeletions(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		user := models.User{Email: "reclaim-batch@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		// Fill reclaimBatchFill older resolved tombstones (unique hashes, no storage
		// records). They sort first by deleted_at; the drain must scan past them without
		// letting them consume the attempt cap or starve the pending candidate.
		older := time.Now().UTC().Add(-time.Hour)
		for i := 0; i < reclaimBatchFill; i++ {
			h, err := mh.Sum([]byte(fmt.Sprintf("filler-%d", i)), mh.SHA2_256, -1)
			require.NoError(tb, err)
			filler := &models.Upload{UserID: user.ID, Hash: h, Protocol: reclaimProtoName, Size: 1}
			require.NoError(tb, ctx.DB().Create(filler).Error)
			require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?", older, filler.ID).Error)
		}

		// The candidate whose byte delete will fail.
		candHash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(candHash, 0, nil))
		cand := &models.Upload{UserID: user.ID, Hash: candHash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(cand).Error)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("9f", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		renter := coreTesting.GetMockRenterService(ctx)
		var deleteCalls int
		renter.On("DeleteObjectForUser", mock.Anything, user.ID, reclaimProtoName, objectKey).
			Return(func(context.Context, uint, string, string) error {
				deleteCalls++
				return errors.New("simulated renter delete failure")
			}).Maybe()

		pin := reclaimPinService(tb, ctx)
		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.Error(tb, err, "the same-run redrive failure must surface")
		assert.Equal(tb, 1, report.Tombstoned)
		assert.Equal(tb, 2, report.Failed, "pass-1 and the same-run redrive both failed")
		assert.Zero(tb, report.BytesDeleted)
		assert.Equal(tb, 1, report.RedriveAttempted, "only the pending candidate counts as an attempt")
		assert.Equal(tb, 2, deleteCalls, "the drain reaches the candidate despite 200 older resolved tombstones")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_RedriveRefusesWhenPinAppears converges the CAS race outcome: a pin
// committed inside the count window leaves a tombstoned upload carrying an active pin with its
// bytes intact; redrive refuses the delete while the pin lives and completes once unpinned.
func TestReclaimOrphanedUploads_RedriveRefusesWhenPinAppears(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		user := models.User{Email: "reclaim-race@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)
		upload := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(upload).Error)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("7e", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		// Simulate the race outcome directly: row tombstoned, pin committed inside the
		// count window, storage record still present. No renter expectation is set, so any
		// DeleteObjectForUser call fails the test.
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			time.Now().UTC(), upload.ID).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: upload.ID, UserID: user.ID}).Error)

		pin := reclaimPinService(tb, ctx)
		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report.RedriveAttempted, "refusing is not an attempt")
		assert.Zero(tb, report.BytesDeleted, "bytes of a tombstoned upload with an active pin must survive")

		var racedRow models.Upload
		require.NoError(tb, ctx.DB().Unscoped().First(&racedRow, upload.ID).Error)
		assert.True(tb, racedRow.DeletedAt.Time.IsZero(), "the pinned row must be restored to visible")

		// Once unpinned, the next run reclaims it through pass 1 and deletes the bytes.
		require.NoError(tb, ctx.DB().Where("upload_id = ?", upload.ID).Delete(&models.Pin{}).Error)
		var deleteCalls int
		renter := coreTesting.GetMockRenterService(ctx)
		renter.On("DeleteObjectForUser", mock.Anything, user.ID, reclaimProtoName, objectKey).
			Return(func(_ context.Context, _ uint, protocol, key string) error {
				deleteCalls++
				// Mimic the real renter: hard-delete the storage record so the same-run
				// redrive pass finds nothing and cannot delete twice.
				require.NoError(tb, ctx.DB().Unscoped().
					Where("protocol = ? AND object_key = ?", protocol, key).
					Delete(&models.RenterObject{}).Error)
				return nil
			}).Maybe()

		report2, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 1, report2.BytesDeleted)
		assert.Equal(tb, 1, deleteCalls)
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_MidScanRestoreDoesNotSkipPendingDeletions verifies the keyset
// cursor: a pinned tombstone restored mid-scan leaves the filter without consuming attempt
// budget, so an OFFSET window would shift past the pending candidate behind it.
func TestReclaimOrphanedUploads_MidScanRestoreDoesNotSkipPendingDeletions(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		user := models.User{Email: "keyset-drain@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		base := time.Now().UTC().Add(-10 * 24 * time.Hour)
		// 199 resolved tombstones (no storage records): scanned, never attempted.
		for i := range reclaimBatchFill - 1 {
			h, err := mh.Sum([]byte(fmt.Sprintf("filler-%d", i)), mh.SHA2_256, -1)
			require.NoError(tb, err)
			filler := &models.Upload{UserID: user.ID, Hash: h, Protocol: reclaimProtoName, Size: 1}
			require.NoError(tb, ctx.DB().Create(filler).Error)
			require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
				base.Add(time.Duration(i)*time.Minute), filler.ID).Error)
		}

		// The 200th row carries an active pin: refused and restored mid-scan, the mutation
		// that would shift an OFFSET window past the pending candidate.
		rh, err := mh.Sum([]byte("keyset-restored"), mh.SHA2_256, -1)
		require.NoError(tb, err)
		restored := &models.Upload{UserID: user.ID, Hash: rh, Protocol: reclaimProtoName, Size: 3}
		require.NoError(tb, ctx.DB().Create(restored).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			base.Add(time.Duration(reclaimBatchFill-1)*time.Minute), restored.ID).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: restored.ID, UserID: user.ID}).Error)

		// The pending candidate sorts just past the first page boundary.
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(reclaimTestMultihash(tb), 0, nil))
		pending := &models.Upload{UserID: user.ID, Hash: reclaimTestMultihash(tb), Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(pending).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			base.Add(time.Duration(reclaimBatchFill)*time.Minute), pending.ID).Error)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("7c", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		pin := reclaimPinService(tb, ctx)
		var deleteCalls int
		renter := coreTesting.GetMockRenterService(ctx)
		renter.On("DeleteObjectForUser", mock.Anything, user.ID, reclaimProtoName, objectKey).
			Return(func(_ context.Context, _ uint, protocol, key string) error {
				deleteCalls++
				require.NoError(tb, ctx.DB().Unscoped().
					Where("protocol = ? AND object_key = ?", protocol, key).
					Delete(&models.RenterObject{}).Error)
				return nil
			}).Maybe()

		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 1, report.BytesDeleted, "the pending candidate must be redriven despite the mid-scan restore")
		assert.Equal(tb, 1, deleteCalls)
		assert.Equal(tb, 1, report.RedriveAttempted, "only the pending candidate counts as an attempt")
		assert.Zero(tb, report.Failed)
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_RestoreRefusesWhenActiveHashTwinExists pins the twin-restore edge:
// when another ACTIVE row already owns the same (protocol, hash), clearing deleted_at would trip
// uk_uploads_protocol_hash_active; the refusal is counted in RestoreRefused and no bytes move.
func TestReclaimOrphanedUploads_RestoreRefusesWhenActiveHashTwinExists(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		user := models.User{Email: "reclaim-twin@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		// The tombstoned row carrying the raced pin.
		raced := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(raced).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			time.Now().UTC().Add(-time.Hour), raced.ID).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: raced.ID, UserID: user.ID}).Error)

		// The active twin that owns the same content; pinned so pass 1 leaves it alone.
		twin := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(twin).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: twin.ID, UserID: user.ID}).Error)

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("5d", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		pin := reclaimPinService(tb, ctx)
		var deleteCalls int
		renter := coreTesting.GetMockRenterService(ctx)
		renter.On("DeleteObjectForUser", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(func(context.Context, uint, string, string) error {
				deleteCalls++
				return nil
			}).Maybe()

		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, deleteCalls, "a refused restore must not move any bytes")
		assert.Zero(tb, report.BytesDeleted)
		assert.Equal(tb, 1, report.RestoreRefused, "the twin pre-check refusal must be counted")
		assert.Zero(tb, report.Failed, "the explicit refusal is logged, not counted as a failure")

		var racedRow models.Upload
		require.NoError(tb, ctx.DB().Unscoped().First(&racedRow, raced.ID).Error)
		assert.False(tb, racedRow.DeletedAt.Time.IsZero(), "the twin blocks the restore; the row stays tombstoned")
		var twinRow models.Upload
		require.NoError(tb, ctx.DB().First(&twinRow, twin.ID).Error)
		assert.True(tb, twinRow.DeletedAt.Time.IsZero(), "the active twin is untouched")

		var records int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.RenterObject{}).
			Where("object_key = ?", objectKey).Count(&records).Error)
		assert.EqualValues(tb, 1, records, "the storage record must survive")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_TombstonedPinnedSharerProtectsBytes closes the cross-row hole: a
// tombstoned upload still carrying an active pin shares its storage record with an unpinned
// re-upload; reclaiming the re-upload must not delete bytes the pinned row still references.
func TestReclaimOrphanedUploads_TombstonedPinnedSharerProtectsBytes(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		user := models.User{Email: "reclaim-crossrow@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		// Tombstoned row holding the raced pin, backdated so pass 2 sees it first.
		pinned := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(pinned).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			time.Now().UTC().Add(-time.Hour), pinned.ID).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: pinned.ID, UserID: user.ID}).Error)

		// The unpinned re-upload sharing the same content: a pass-1 candidate.
		reupload := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(reupload).Error)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   objectKey,
			SiaObjectID: strings.Repeat("e4", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		pin := reclaimPinService(tb, ctx)
		var deleteCalls int
		renter := coreTesting.GetMockRenterService(ctx)
		renter.On("DeleteObjectForUser", mock.Anything, user.ID, reclaimProtoName, objectKey).
			Return(func(_ context.Context, _ uint, protocol, key string) error {
				deleteCalls++
				require.NoError(tb, ctx.DB().Unscoped().
					Where("protocol = ? AND object_key = ?", protocol, key).
					Delete(&models.RenterObject{}).Error)
				return nil
			}).Maybe()

		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, deleteCalls, "bytes shared with a pinned tombstoned row must survive")
		assert.Zero(tb, report.BytesDeleted)
		assert.Equal(tb, 1, report.Tombstoned, "the unpinned twin is tombstoned; its deletion defers")

		var pinnedRow models.Upload
		require.NoError(tb, ctx.DB().First(&pinnedRow, pinned.ID).Error)
		assert.True(tb, pinnedRow.DeletedAt.Time.IsZero(), "the pinned row is restored to visible by the restore path")

		var reuploadRow models.Upload
		require.NoError(tb, ctx.DB().Unscoped().First(&reuploadRow, reupload.ID).Error)
		assert.False(tb, reuploadRow.DeletedAt.Time.IsZero(), "the twin stays tombstoned until the pin is released")

		var records int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.RenterObject{}).
			Where("object_key = ?", objectKey).Count(&records).Error)
		assert.EqualValues(tb, 1, records, "the storage record must survive")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_MixedPageClassification pins that bulk classification skips only
// resolved and deferred rows; candidates and pinned rows are still processed.
func TestReclaimOrphanedUploads_MixedPageClassification(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		user := models.User{Email: "reclaim-mixed@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		resolvedHash, err := mh.Sum([]byte("mixed-resolved"), mh.SHA2_256, -1)
		require.NoError(tb, err)
		resolved := &models.Upload{UserID: user.ID, Hash: resolvedHash, Protocol: reclaimProtoName, Size: 1}
		require.NoError(tb, ctx.DB().Create(resolved).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			time.Now().UTC().Add(-3*time.Hour), resolved.ID).Error)

		deferredHash, err := mh.Sum([]byte("mixed-deferred"), mh.SHA2_256, -1)
		require.NoError(tb, err)
		deferredUpload := &models.Upload{UserID: user.ID, Hash: deferredHash, Protocol: reclaimProtoName, Size: 5}
		require.NoError(tb, ctx.DB().Create(deferredUpload).Error)
		deferredKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(deferredHash, 0, nil))
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   deferredKey,
			SiaObjectID: strings.Repeat("cd", 32),
			Size:        5,
			Status:      models.RenterObjectStatusPacking,
		}).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			time.Now().UTC().Add(-2*time.Hour), deferredUpload.ID).Error)

		candHash := reclaimTestMultihash(tb)
		candKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(candHash, 0, nil))
		cand := &models.Upload{UserID: user.ID, Hash: candHash, Protocol: reclaimProtoName, Size: 17}
		require.NoError(tb, ctx.DB().Create(cand).Error)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   candKey,
			SiaObjectID: strings.Repeat("ef", 32),
			Size:        17,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			time.Now().UTC().Add(-time.Hour), cand.ID).Error)

		pinnedHash, err := mh.Sum([]byte("mixed-pinned"), mh.SHA2_256, -1)
		require.NoError(tb, err)
		pinned := &models.Upload{UserID: user.ID, Hash: pinnedHash, Protocol: reclaimProtoName, Size: 9}
		require.NoError(tb, ctx.DB().Create(pinned).Error)
		pinnedKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(pinnedHash, 0, nil))
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    reclaimProtoName,
			Bucket:      reclaimProtoName,
			ObjectKey:   pinnedKey,
			SiaObjectID: strings.Repeat("ab", 32),
			Size:        9,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
			time.Now().UTC(), pinned.ID).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: pinned.ID, UserID: user.ID}).Error)

		renter := coreTesting.GetMockRenterService(ctx)
		var deleteCalls int
		renter.On("DeleteObjectForUser", mock.Anything, user.ID, reclaimProtoName, candKey).
			Return(func(_ context.Context, _ uint, protocol, key string) error {
				deleteCalls++
				require.NoError(tb, ctx.DB().Unscoped().
					Where("protocol = ? AND object_key = ?", protocol, key).
					Delete(&models.RenterObject{}).Error)
				return nil
			}).Maybe()

		pin := reclaimPinService(tb, ctx)
		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report.OrphansScanned, "pass 1 finds no active zero-pin uploads")
		assert.Equal(tb, 1, report.RedriveAttempted, "only the candidate consumes budget")
		assert.Equal(tb, 1, report.BytesDeleted)
		assert.Zero(tb, report.RestoreRefused, "no twin blocks the pinned row's restore")
		assert.Equal(tb, 1, deleteCalls)

		for _, id := range []uint{resolved.ID, deferredUpload.ID, cand.ID} {
			var row models.Upload
			require.NoError(tb, ctx.DB().Unscoped().First(&row, id).Error)
			assert.False(tb, row.DeletedAt.Time.IsZero(), "upload %d must stay tombstoned", id)
		}
		var pinnedRow models.Upload
		require.NoError(tb, ctx.DB().First(&pinnedRow, pinned.ID).Error)
		assert.True(tb, pinnedRow.DeletedAt.Time.IsZero(), "the pinned row must be restored to visible")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_AbandonedProbeCountsStuckBytes pins that tombstones past the redrive
// window with stored bytes count in Abandoned and are never deleted; pinned rows are not counted.
func TestReclaimOrphanedUploads_AbandonedProbeCountsStuckBytes(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		user := models.User{Email: "reclaim-abandoned@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		newTombstone := func(content string, size uint64, age time.Duration) (*models.Upload, string) {
			h, err := mh.Sum([]byte(content), mh.SHA2_256, -1)
			require.NoError(tb, err)
			upload := &models.Upload{UserID: user.ID, Hash: h, Protocol: reclaimProtoName, Size: size}
			require.NoError(tb, ctx.DB().Create(upload).Error)
			key := proto.EncodeFileName(core.NewStorageHashFromMultihash(h, 0, nil))
			require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ? WHERE id = ?",
				time.Now().UTC().Add(-age), upload.ID).Error)
			return upload, key
		}

		_, stuckKey := newTombstone("abandoned-stuck", 7, 40*24*time.Hour)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: reclaimProtoName, Bucket: reclaimProtoName, ObjectKey: stuckKey,
			SiaObjectID: strings.Repeat("11", 32), Size: 7, Status: models.RenterObjectStatusUploaded,
		}).Error)

		_, _ = newTombstone("abandoned-gone", 3, 45*24*time.Hour)

		pinnedUpload, pinnedKey := newTombstone("abandoned-pinned", 9, 40*24*time.Hour)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: reclaimProtoName, Bucket: reclaimProtoName, ObjectKey: pinnedKey,
			SiaObjectID: strings.Repeat("22", 32), Size: 9, Status: models.RenterObjectStatusUploaded,
		}).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: pinnedUpload.ID, UserID: user.ID}).Error)

		_, candKey := newTombstone("abandoned-candidate", 17, 2*time.Hour)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: reclaimProtoName, Bucket: reclaimProtoName, ObjectKey: candKey,
			SiaObjectID: strings.Repeat("33", 32), Size: 17, Status: models.RenterObjectStatusUploaded,
		}).Error)

		renter := coreTesting.GetMockRenterService(ctx)
		var deleteCalls int
		renter.On("DeleteObjectForUser", mock.Anything, user.ID, reclaimProtoName, candKey).
			Return(func(_ context.Context, _ uint, protocol, key string) error {
				deleteCalls++
				require.NoError(tb, ctx.DB().Unscoped().
					Where("protocol = ? AND object_key = ?", protocol, key).
					Delete(&models.RenterObject{}).Error)
				return nil
			}).Maybe()

		pin := reclaimPinService(tb, ctx)
		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, report.OrphansScanned, "pass 1 finds no active zero-pin uploads")
		assert.Equal(tb, 1, report.Abandoned, "only the old tombstone with stored bytes is abandoned")
		assert.Equal(tb, 1, report.BytesDeleted)
		assert.Equal(tb, 1, report.RedriveAttempted)
		assert.Equal(tb, 1, deleteCalls, "the in-window candidate deletes; abandoned rows are never deleted")

		var stuckRecords int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.RenterObject{}).
			Where("object_key = ?", stuckKey).Count(&stuckRecords).Error)
		assert.EqualValues(tb, 1, stuckRecords, "abandoned bytes stay in storage")

		var pinnedRow models.Upload
		require.NoError(tb, ctx.DB().Unscoped().First(&pinnedRow, pinnedUpload.ID).Error)
		assert.False(tb, pinnedRow.DeletedAt.Time.IsZero(), "the pinned tombstone stays hidden; restore happens in-window only")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_ProbeCoversBeyondResolvedWall pins that a wall of resolved old
// tombstones does not blind the probe: an abandonment behind it is still counted in one run.
func TestReclaimOrphanedUploads_ProbeCoversBeyondResolvedWall(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		user := models.User{Email: "reclaim-wall@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		var wall []models.Upload
		for i := 0; i < 250; i++ {
			h, err := mh.Sum([]byte(fmt.Sprintf("wall-%d", i)), mh.SHA2_256, -1)
			require.NoError(tb, err)
			wall = append(wall, models.Upload{UserID: user.ID, Hash: h, Protocol: reclaimProtoName, Size: 5})
		}
		require.NoError(tb, ctx.DB().Create(&wall).Error)

		// The abandoned row is created last so the shared deleted_at keeps it behind the wall in
		// (deleted_at, id) order; a fixed first page of 200 rows would never reach it.
		h, err := mh.Sum([]byte("behind-the-wall"), mh.SHA2_256, -1)
		require.NoError(tb, err)
		require.NoError(tb, ctx.DB().Create(&models.Upload{UserID: user.ID, Hash: h, Protocol: reclaimProtoName, Size: 5}).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ?",
			time.Now().UTC().Add(-40*24*time.Hour)).Error)

		key := proto.EncodeFileName(core.NewStorageHashFromMultihash(h, 0, nil))
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: reclaimProtoName, Bucket: reclaimProtoName, ObjectKey: key,
			SiaObjectID: strings.Repeat("44", 32), Size: 5, Status: models.RenterObjectStatusUploaded,
		}).Error)

		pin := reclaimPinService(tb, ctx)
		report, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 1, report.Abandoned, "the abandonment behind the resolved wall is still found")
		assert.Zero(tb, report.BytesDeleted, "abandoned bytes are never deleted")
		assert.Zero(tb, report.RedriveAttempted, "no in-window tombstones exist")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_ProbeCursorResumesAcrossRuns pins that a backlog larger than one
// run's scan budget continues from the keyset cursor on the next run instead of rescanning.
func TestReclaimOrphanedUploads_ProbeCursorResumesAcrossRuns(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		user := models.User{Email: "reclaim-cursor@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		// 801 resolved tombstones exceed the per-run probe budget (4 x 200 scan pages); only the
		// newest one still has stored bytes, so run 1 ends mid-set and run 2 must finish it.
		var rows []models.Upload
		for i := 0; i < 801; i++ {
			h, err := mh.Sum([]byte(fmt.Sprintf("cursor-%d", i)), mh.SHA2_256, -1)
			require.NoError(tb, err)
			rows = append(rows, models.Upload{UserID: user.ID, Hash: h, Protocol: reclaimProtoName, Size: 5})
		}
		require.NoError(tb, ctx.DB().Create(&rows).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ?",
			time.Now().UTC().Add(-40*24*time.Hour)).Error)

		hLast, err := mh.Sum([]byte("cursor-800"), mh.SHA2_256, -1)
		require.NoError(tb, err)
		lastKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hLast, 0, nil))
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: reclaimProtoName, Bucket: reclaimProtoName, ObjectKey: lastKey,
			SiaObjectID: strings.Repeat("55", 32), Size: 5, Status: models.RenterObjectStatusUploaded,
		}).Error)

		pin := reclaimPinService(tb, ctx)
		run1, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Zero(tb, run1.Abandoned, "the first run exhausts its scan budget before the stored bytes")
		run2, err := pin.ReclaimOrphanedUploads(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 1, run2.Abandoned, "the second run resumes from the cursor and finds the last row")
	}, reclaimPinOpts()...)
}

// TestReclaimOrphanedUploads_ConcurrentProbeRunsStayRaceFree pins that overlapping reclaim runs do
// not race on the probe cursor: two goroutines drain an out-of-window backlog at once, both complete
// cleanly, and neither run deletes bytes or attempts a redrive.
func TestReclaimOrphanedUploads_ConcurrentProbeRunsStayRaceFree(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		reclaimTestProtocol(tb)
		user := models.User{Email: "reclaim-concurrent@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		// 601 out-of-window tombstones span four probe pages, so two concurrent runs interleave
		// cursor loads and saves throughout the drain. No renter fixtures: the probe only scans
		// and reports, which keeps the mock surface out of the concurrent path entirely.
		var rows []models.Upload
		for i := 0; i < 601; i++ {
			h, err := mh.Sum([]byte(fmt.Sprintf("concurrent-%d", i)), mh.SHA2_256, -1)
			require.NoError(tb, err)
			rows = append(rows, models.Upload{UserID: user.ID, Hash: h, Protocol: reclaimProtoName, Size: 5})
		}
		require.NoError(tb, ctx.DB().Create(&rows).Error)
		require.NoError(tb, ctx.DB().Exec("UPDATE uploads SET deleted_at = ?",
			time.Now().UTC().Add(-40*24*time.Hour)).Error)

		type runResult struct {
			report service.ReclaimReport
			err    error
		}
		pin := reclaimPinService(tb, ctx)
		results := make([]runResult, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				report, err := pin.ReclaimOrphanedUploads(context.Background())
				results[i] = runResult{report: report, err: err}
			}(i)
		}
		wg.Wait()
		for i := 0; i < 2; i++ {
			require.NoError(tb, results[i].err, "concurrent run %d completes cleanly", i)
			assert.Zero(tb, results[i].report.BytesDeleted, "a concurrent probe run never deletes bytes")
			assert.Zero(tb, results[i].report.RedriveAttempted, "a concurrent probe run never attempts redrive")
		}
	}, reclaimPinOpts()...)
}
