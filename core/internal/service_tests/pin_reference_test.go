package service_tests

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	"go.lumeweb.com/portal/db/models"
)

// dbQueryTimeout bounds direct DB access in these tests so a hung query fails instead of
// stalling the whole suite.
const dbQueryTimeout = 10 * time.Second

// boundedDB returns the test database handle with a timeout context attached for direct
// query use inside a test case.
func boundedDB(tb coreTesting.TB, ctx coreTesting.TestContext) *gorm.DB {
	qctx, cancel := context.WithTimeout(ctx.GetContext(), dbQueryTimeout)
	tb.Cleanup(cancel)
	return ctx.DB().WithContext(qctx)
}

// Pin-reference authority tests: ACTIVE pins under GORM's default scope are the
// single source of truth for reference checks (no independent counters exist).
// These prove the canonical helpers' semantics and that DeleteUpload agrees.

// TestPinService_ActivePinTruth_CanonicalHelpers proves the canonical helpers'
// active-pin semantics: a pin exists -> referenced; once every pin is unpinned ->
// not referenced; soft-deleted pin rows never count as references.
func TestPinService_ActivePinTruth_CanonicalHelpers(t *testing.T) {
	const protocol = "active_pin_truth"
	opts := releaseFixture(t, protocol)
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)

		upload, hash := seedUnpinUpload(tb, ctx, protocol, []byte("truth-content"), 1, 2)

		// Pin exists -> referenced, for every account holding a pin and nobody else.
		pins, err := pinService.GetAllPinsByHash(context.Background(), hash)
		require.NoError(tb, err)
		assert.Len(tb, pins, 2, "both active pins must be returned by the canonical helper")

		pinnedGlobal, err := pinService.UploadPinnedGlobal(context.Background(), hash)
		require.NoError(tb, err)
		assert.True(tb, pinnedGlobal, "hash must read as referenced while any active pin exists")

		pinnedByUser1, err := pinService.UploadPinnedByUser(context.Background(), hash, 1)
		require.NoError(tb, err)
		assert.True(tb, pinnedByUser1)

		pinnedByUser3, err := pinService.UploadPinnedByUser(context.Background(), hash, 3)
		require.NoError(tb, err)
		assert.False(tb, pinnedByUser3, "an account without a pin must not see a reference")

		// Unpin one user -> still referenced by the other.
		require.NoError(tb, pinService.DeletePinByHash(context.Background(), protocol, hash, 1))

		pins, err = pinService.GetAllPinsByHash(context.Background(), hash)
		require.NoError(tb, err)
		assert.Len(tb, pins, 1, "only the remaining active pin must be returned")

		pinnedGlobal, err = pinService.UploadPinnedGlobal(context.Background(), hash)
		require.NoError(tb, err)
		assert.True(tb, pinnedGlobal)

		// Unpin the last user -> not referenced anymore, and the upload row survives
		// (unpin is reference bookkeeping only; reclaim is background work).
		require.NoError(tb, pinService.DeletePinByHash(context.Background(), protocol, hash, 2))

		pins, err = pinService.GetAllPinsByHash(context.Background(), hash)
		require.NoError(tb, err)
		assert.Empty(tb, pins, "no active pins means no references")

		pinnedGlobal, err = pinService.UploadPinnedGlobal(context.Background(), hash)
		require.NoError(tb, err)
		assert.False(tb, pinnedGlobal)

		var intact models.Upload
		require.NoError(tb, boundedDB(tb, ctx).First(&intact, upload.ID).Error,
			"upload row must survive the last unpin")
	}, opts...)
}

// TestPinService_ActivePinTruth_SoftDeletedPinsDoNotCount proves the default-scope
// consistency: a soft-deleted pin row is not an active pin and must never make a
// hash read as referenced through either canonical helper.
func TestPinService_ActivePinTruth_SoftDeletedPinsDoNotCount(t *testing.T) {
	const protocol = "soft_deleted_pins_not_counted"
	opts := releaseFixture(t, protocol)
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)

		upload, hash := seedUnpinUpload(tb, ctx, protocol, []byte("soft-delete-content"), 1)

		var pin models.Pin
		require.NoError(tb, boundedDB(tb, ctx).First(&pin, &models.Pin{UploadID: upload.ID, UserID: 1}).Error)

		// Soft-delete the pin row out-of-band (the unpin path hard-deletes, but the
		// default scope must exclude soft-deleted rows regardless of how they got there).
		require.NoError(tb, boundedDB(tb, ctx).Exec("UPDATE pins SET deleted_at = ? WHERE id = ?",
			time.Now(), pin.ID).Error)

		pins, err := pinService.GetAllPinsByHash(context.Background(), hash)
		require.NoError(tb, err)
		assert.Empty(tb, pins, "soft-deleted pin rows must not count as active pins")

		pinnedGlobal, err := pinService.UploadPinnedGlobal(context.Background(), hash)
		require.NoError(tb, err)
		assert.False(tb, pinnedGlobal, "a soft-deleted pin must not read as a reference")
	}, opts...)
}

// TestPinService_ActivePinTruth_DeleteUploadAgreesWithCanonicalHelpers proves
// DeleteUpload's inline active-pin count agrees with the canonical helpers: it
// refuses while an active pin exists and tombstones the upload only once no pins
// remain (uploads are tombstoned only, never hard-deleted portal-side).
func TestPinService_ActivePinTruth_DeleteUploadAgreesWithCanonicalHelpers(t *testing.T) {
	const protocol = "delete_upload_agreement"
	opts := releaseFixture(t, protocol)
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		upload, hash := seedUnpinUpload(tb, ctx, protocol, []byte("delete-agreement-content"), 1)

		// Canonical helper says referenced -> DeleteUpload must refuse.
		pinnedGlobal, err := pinService.UploadPinnedGlobal(context.Background(), hash)
		require.NoError(tb, err)
		require.True(tb, pinnedGlobal)

		err = uploadService.DeleteUpload(context.Background(), protocol, hash)
		require.Error(tb, err)
		var accountErr *core.Error
		require.ErrorAs(tb, err, &accountErr)
		assert.Equal(tb, core.ErrKeyUploadStillReferenced, accountErr.Key)

		_, err = uploadService.GetUpload(context.Background(), protocol, hash)
		require.NoError(tb, err, "refused delete must leave the upload row intact")

		// Unpin everything -> canonical helper says not referenced -> DeleteUpload
		// succeeds and tombstones the upload row (no hard delete portal-side).
		require.NoError(tb, pinService.DeletePinByHash(context.Background(), protocol, hash, 1))

		pinnedGlobal, err = pinService.UploadPinnedGlobal(context.Background(), hash)
		require.NoError(tb, err)
		require.False(tb, pinnedGlobal)

		require.NoError(tb, uploadService.DeleteUpload(context.Background(), protocol, hash))

		_, err = uploadService.GetUpload(context.Background(), protocol, hash)
		assert.ErrorIs(tb, err, gorm.ErrRecordNotFound,
			"tombstoned upload must not resolve through the default scope")

		var tombstoned models.Upload
		require.NoError(tb, boundedDB(tb, ctx).Unscoped().First(&tombstoned, upload.ID).Error,
			"upload row must survive as a tombstone, never be hard-deleted")
		assert.True(tb, tombstoned.DeletedAt.Valid, "DeleteUpload must soft-delete (tombstone) the upload row")
	}, opts...)
}
