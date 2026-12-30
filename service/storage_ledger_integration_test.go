package service_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"

	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	"go.lumeweb.com/portal/db/models"
	indexd "go.lumeweb.com/portal/service/internal/indexd"
	svcTesting "go.lumeweb.com/portal/service/testing"
)

// Integration tests for the ledger delete contract: the row outlives every reference to its
// content, a copy-scoped delete succeeds while references remain, and only a zero-reference
// delete removes the row. Ceiling: the SDK is mocked, so these prove DB-level behavior only.
// siastorage slab pruning needs a real-service test.

var (
	ledgerSeedA = func() (s [32]byte) { s[0] = 0x41; s[31] = 0x51; return }()
	ledgerSeedB = func() (s [32]byte) { s[0] = 0x71; s[31] = 0x81; return }()
)

// ledgerObjectID builds the types.Hash256 that a repeated hex fill decodes to, matching
// insertImportableObject's SiaObjectID fixture.
func ledgerObjectID(fill byte) types.Hash256 {
	var id types.Hash256
	for i := range id {
		id[i] = fill
	}
	return id
}

// ledgerSpace seeds a renter_spaces registry row for userID and returns the mock handle that
// SharedSpace resolves for that user's seed.
func ledgerSpace(tb coreTesting.TB, ctx coreTesting.TestContext, mockSDK *svcTesting.MockRenterSDK, userID uint, seed [32]byte) *svcTesting.MockSpaceHandle {
	insertSpaceRow(tb, ctx, userID, reclaimProtoName, seed)
	if mockSDK.SpaceHandlesBySeed == nil {
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{}
	}
	handle := &svcTesting.MockSpaceHandle{Objects: map[types.Hash256]*sdk.Object{}}
	mockSDK.SpaceHandlesBySeed[seed] = handle
	return handle
}

// TestLedgerDelete_SharedReference_RowSurvives: A releases its own reference so B's pin is the
// only survivor; deleting A's copy leaves the ledger row at uploaded and B untouched, and B's
// re-import succeeds through the idempotent path.
func TestLedgerDelete_SharedReference_RowSurvives(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		userA := models.User{Email: "ledger-shared-a@example.com"}
		userB := models.User{Email: "ledger-shared-b@example.com"}
		require.NoError(tb, ctx.DB().Create(&userA).Error)
		require.NoError(tb, ctx.DB().Create(&userB).Error)

		upload := &models.Upload{UserID: userA.ID, Hash: hash, Protocol: reclaimProtoName, Size: 10}
		require.NoError(tb, ctx.DB().Create(upload).Error)
		pinA := &models.Pin{UploadID: upload.ID, UserID: userA.ID}
		require.NoError(tb, ctx.DB().Create(pinA).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: upload.ID, UserID: userB.ID}).Error)

		// Release A's own reference so B's pin is the only surviving one; the row must stay
		// alive on cross-user references alone.
		require.NoError(tb, ctx.DB().Delete(pinA).Error)
		require.NoError(tb, ctx.DB().Delete(upload).Error)

		insertImportableObject(tb, ctx, objectKey)

		mockSDK.UnsealObj = sdk.NewEmptyObject()
		handleA := ledgerSpace(tb, ctx, mockSDK, userA.ID, ledgerSeedA)
		handleB := ledgerSpace(tb, ctx, mockSDK, userB.ID, ledgerSeedB)

		require.NoError(tb, renter.DeleteObjectWithProvenance(context.Background(), userA.ID, reclaimProtoName, objectKey, hash))

		assert.Equal(tb, []types.Hash256{ledgerObjectID(0xab)}, handleA.DeletedIDs,
			"A's copy must be removed from A's space")
		assert.Empty(tb, handleB.DeletedIDs, "B's copy must stay untouched")
		assert.Empty(tb, mockSDK.DeletedObjs, "space-routed delete must not touch the account path")

		var row models.RenterObject
		require.NoError(tb, ctx.DB().Where("protocol = ? AND object_key = ?", reclaimProtoName, objectKey).First(&row).Error)
		assert.Equal(tb, models.RenterObjectStatusUploaded, row.Status, "ledger row must survive at uploaded")

		var pins int64
		require.NoError(tb, ctx.DB().Model(&models.Pin{}).Where("user_id = ?", userB.ID).Count(&pins).Error)
		assert.EqualValues(tb, 1, pins, "B's pin must stay intact")

		// B re-imports through the idempotent path: B's space already holds the object.
		handleB.Objects[mockSDK.UnsealObj.ID()] = mockSDK.UnsealObj
		require.NoError(tb, renter.ImportObjectToSpace(context.Background(), userB.ID, reclaimProtoName, []byte(objectKey)))
		assert.Empty(tb, handleB.PinnedObjs, "idempotent re-import must not pin a second time")
	}, opt)
}

// TestLedgerDelete_LastReference_RowRemoved: with every reference released, the delete
// hard-deletes the row and invokes backing deletion; re-import then fails because the content
// is gone everywhere.
func TestLedgerDelete_LastReference_RowRemoved(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		userA := models.User{Email: "ledger-last-a@example.com"}
		require.NoError(tb, ctx.DB().Create(&userA).Error)

		// Reference released: the upload is tombstoned and never held an active pin, the shape
		// reclaim leaves behind before byte deletion.
		upload := &models.Upload{UserID: userA.ID, Hash: hash, Protocol: reclaimProtoName, Size: 10}
		require.NoError(tb, ctx.DB().Create(upload).Error)
		require.NoError(tb, ctx.DB().Delete(&upload).Error)

		insertImportableObject(tb, ctx, objectKey)

		handleA := ledgerSpace(tb, ctx, mockSDK, userA.ID, ledgerSeedA)

		require.NoError(tb, renter.DeleteObjectWithProvenance(context.Background(), userA.ID, reclaimProtoName, objectKey, hash))

		var rows int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.RenterObject{}).
			Where("protocol = ? AND object_key = ?", reclaimProtoName, objectKey).Count(&rows).Error)
		assert.Zero(tb, rows, "last-reference delete must hard-delete the ledger row")
		assert.Equal(tb, []types.Hash256{ledgerObjectID(0xab)}, handleA.DeletedIDs,
			"backing deletion must be invoked through the owner's space")

		err := renter.ImportObjectToSpace(context.Background(), userA.ID, reclaimProtoName, []byte(objectKey))
		assert.True(tb, core.IsRenterErrorType(err, core.ErrKeyRenterObjectNotImportable),
			"re-import after last-reference delete must fail closed: content is gone everywhere")
	}, opt)
}

// TestLedgerImport_MissingRow_FailsClosed pins the historical-orphan contract: a missing row has
// no reconstruction source under the current schema, so import fails closed with the typed error.
func TestLedgerImport_MissingRow_FailsClosed(t *testing.T) {
	slabSize := int64(1024)
	renter, _, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		userB := models.User{Email: "ledger-orphan-b@example.com"}
		require.NoError(tb, ctx.DB().Create(&userB).Error)

		err := renter.ImportObjectToSpace(context.Background(), userB.ID, reclaimProtoName, []byte(objectKey))
		assert.True(tb, core.IsRenterErrorType(err, core.ErrKeyRenterObjectNotImportable),
			"missing row with no reconstruction source must fail closed")
	}, opt)
}

// TestLedgerDelete_AccountPath_BytesSurviveWhileReferenced: an owner-0 delete consults the
// guard and, while references remain, leaves the shared account bytes and the ledger row alone.
func TestLedgerDelete_AccountPath_BytesSurviveWhileReferenced(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		userB := models.User{Email: "ledger-account-b@example.com"}
		require.NoError(tb, ctx.DB().Create(&userB).Error)
		upload := &models.Upload{UserID: userB.ID, Hash: hash, Protocol: reclaimProtoName, Size: 10}
		require.NoError(tb, ctx.DB().Create(upload).Error)
		require.NoError(tb, ctx.DB().Create(&models.Pin{UploadID: upload.ID, UserID: userB.ID}).Error)

		insertImportableObject(tb, ctx, objectKey)

		require.NoError(tb, renter.DeleteObjectWithProvenance(context.Background(), 0, reclaimProtoName, objectKey, hash))

		assert.Empty(tb, mockSDK.DeletedObjs, "shared account bytes must survive while referenced")
		var row models.RenterObject
		require.NoError(tb, ctx.DB().Where("protocol = ? AND object_key = ?", reclaimProtoName, objectKey).First(&row).Error)
		assert.Equal(tb, models.RenterObjectStatusUploaded, row.Status, "ledger row must survive at uploaded")
	}, opt)
}

// TestLedgerDelete_OwnReferenceCopyScoped_ThenReleaseGcsRow walks the repair-shaped lifecycle.
// While the caller's own upload and pin remain, a provenance delete stays copy-scoped.
// After every reference is released, the next delete hard-deletes the row and re-import fails closed.
func TestLedgerDelete_OwnReferenceCopyScoped_ThenReleaseGcsRow(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		proto := reclaimTestProtocol(tb)
		hash := reclaimTestMultihash(tb)
		objectKey := proto.EncodeFileName(core.NewStorageHashFromMultihash(hash, 0, nil))

		user := models.User{Email: "ledger-lifecycle@example.com"}
		require.NoError(tb, ctx.DB().Create(&user).Error)

		upload := &models.Upload{UserID: user.ID, Hash: hash, Protocol: reclaimProtoName, Size: 10}
		require.NoError(tb, ctx.DB().Create(upload).Error)
		pin := &models.Pin{UploadID: upload.ID, UserID: user.ID}
		require.NoError(tb, ctx.DB().Create(pin).Error)

		insertImportableObject(tb, ctx, objectKey)
		handle := ledgerSpace(tb, ctx, mockSDK, user.ID, ledgerSeedA)

		// Phase 1: the caller's own upload and pin still count as references, so the delete is
		// copy-scoped: their space copy goes and the row stays at uploaded.
		require.NoError(tb, renter.DeleteObjectWithProvenance(context.Background(), user.ID, reclaimProtoName, objectKey, hash))
		assert.Equal(tb, []types.Hash256{ledgerObjectID(0xab)}, handle.DeletedIDs,
			"the caller's space copy must be removed while own references remain")
		var row models.RenterObject
		require.NoError(tb, ctx.DB().Where("protocol = ? AND object_key = ?", reclaimProtoName, objectKey).First(&row).Error)
		assert.Equal(tb, models.RenterObjectStatusUploaded, row.Status, "own active reference must keep the ledger row alive")

		// Phase 2: release every reference (reclaim shape: tombstoned upload, no pins), then delete
		// again; zero references hard-delete the row and invoke backing deletion once more.
		require.NoError(tb, ctx.DB().Delete(pin).Error)
		require.NoError(tb, ctx.DB().Delete(upload).Error)

		require.NoError(tb, renter.DeleteObjectWithProvenance(context.Background(), user.ID, reclaimProtoName, objectKey, hash))
		assert.Equal(tb, []types.Hash256{ledgerObjectID(0xab), ledgerObjectID(0xab)}, handle.DeletedIDs,
			"the zero-reference tail must invoke backing deletion again")
		var rows int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.RenterObject{}).
			Where("protocol = ? AND object_key = ?", reclaimProtoName, objectKey).Count(&rows).Error)
		assert.Zero(tb, rows, "zero-reference delete must hard-delete the ledger row")

		// Phase 3: with the row gone there is no reconstruction source; import fails closed.
		err := renter.ImportObjectToSpace(context.Background(), user.ID, reclaimProtoName, []byte(objectKey))
		assert.True(tb, core.IsRenterErrorType(err, core.ErrKeyRenterObjectNotImportable),
			"re-import after the row is gone must fail closed")
	}, opt)
}
