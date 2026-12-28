package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"
	"gorm.io/datatypes"

	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/service"
	indexd "go.lumeweb.com/portal/service/internal/indexd"
	svcTesting "go.lumeweb.com/portal/service/testing"
)

// importSpaceSeeds are deterministic key material for the per-user space fixtures.
var (
	importSeedUser1 = func() (s [32]byte) {
		s[0] = 0x51
		s[31] = 0x52
		return
	}()
	importSeedUser2 = func() (s [32]byte) {
		s[0] = 0x73
		s[31] = 0x74
		return
	}()
)

// insertImportableObject persists the sealed uploaded record import cases start from.
func insertImportableObject(tb coreTesting.TB, ctx coreTesting.TestContext, objectKey string) {
	require.NoError(tb, ctx.DB().Create(&models.RenterObject{
		Protocol:    "sia",
		Bucket:      "sia",
		ObjectKey:   objectKey,
		SiaObjectID: strings.Repeat("ab", 32),
		SealedData:  datatypes.JSON([]byte(`{"encryptedDataKey":null}`)),
		Size:        10,
		Status:      models.RenterObjectStatusUploaded,
	}).Error)
}

// importSetup wires the renter service with two registered spaces and one mock
// handle per seed. Separate handles keep presence checks per space; a shared
// handle would leak presence across users.
func importSetup(tb coreTesting.TB, ctx coreTesting.TestContext, renter *service.RenterService, mockSDK *svcTesting.MockRenterSDK) (*svcTesting.MockSpaceHandle, *svcTesting.MockSpaceHandle) {
	mockSDK.UnsealObj = sdk.NewEmptyObject()
	insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
	insertSpaceRow(tb, ctx, 2, "sia", importSeedUser2)
	handleUser1 := &svcTesting.MockSpaceHandle{Objects: map[types.Hash256]*sdk.Object{}}
	handleUser2 := &svcTesting.MockSpaceHandle{Objects: map[types.Hash256]*sdk.Object{}}
	mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{
		importSeedUser1: handleUser1,
		importSeedUser2: handleUser2,
	}
	return handleUser1, handleUser2
}

// TestImportObjectToSpace_SecondUser_NoReupload proves cross-account import: the
// sealed record is pinned into another user's space with no upload activity.
func TestImportObjectToSpace_SecondUser_NoReupload(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, mockStaging, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "import-target.dat")
		handleUser1, handleUser2 := importSetup(tb, ctx, renter, mockSDK)

		require.NoError(tb, renter.ImportObjectToSpace(context.Background(), 2, "sia", []byte("import-target.dat")))

		assert.Len(tb, handleUser2.PinnedObjs, 1, "object must be pinned into the target user's space")
		assert.Empty(tb, handleUser1.PinnedObjs, "the other registered space must stay untouched")
		assert.Zero(tb, mockSDK.Upload.AddCallCount, "import must not move bytes through an upload")
		assert.Zero(tb, mockSDK.SealCalls, "import must not re-seal the record")
		assert.Empty(tb, mockStaging.Data, "import must not stage anything")
		assert.Zero(tb, mockSDK.CreateSpaceCalls, "registered spaces must be reused, not re-created")

		var rows int64
		require.NoError(tb, ctx.DB().Model(&models.RenterObject{}).Count(&rows).Error)
		assert.EqualValues(tb, 1, rows, "import must not create renter_objects rows")
	}, opt)
}

// TestImportObjectToSpace_Idempotent_PerSpace proves re-import into a space that
// already holds the object pins nothing (a space cannot change an existing data
// key), while a different user's space still imports independently.
func TestImportObjectToSpace_Idempotent_PerSpace(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "idempotent.dat")
		handleUser1, handleUser2 := importSetup(tb, ctx, renter, mockSDK)

		require.NoError(tb, renter.ImportObjectToSpace(context.Background(), 2, "sia", []byte("idempotent.dat")))
		require.NoError(tb, renter.ImportObjectToSpace(context.Background(), 2, "sia", []byte("idempotent.dat")))
		assert.Len(tb, handleUser2.PinnedObjs, 1, "re-import must not pin a second time")

		require.NoError(tb, renter.ImportObjectToSpace(context.Background(), 1, "sia", []byte("idempotent.dat")))
		assert.Len(tb, handleUser1.PinnedObjs, 1, "a different user's space must still import")

		assert.Empty(tb, handleUser2.DeletedIDs, "import must never delete")
		assert.Empty(tb, mockSDK.DeletedObjs, "import must never delete from the account path")
	}, opt)
}

// TestImportObjectToSpace_NoSealedRecord_TypedError proves the typed error fires
// for every state that has no reconstructible record, and that failed imports
// leave the database and the space untouched.
func TestImportObjectToSpace_NoSealedRecord_TypedError(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertSpaceRow(tb, ctx, 2, "sia", importSeedUser2)
		handleUser2 := &svcTesting.MockSpaceHandle{Objects: map[types.Hash256]*sdk.Object{}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser2: handleUser2}

		err := renter.ImportObjectToSpace(context.Background(), 2, "sia", []byte("missing.dat"))
		require.Error(tb, err)
		assert.True(tb, core.IsRenterErrorType(err, core.ErrKeyRenterObjectNotImportable),
			"missing record must surface the typed error, got %v", err)

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    "sia",
			Bucket:      "sia",
			ObjectKey:   "unsealed.dat",
			SiaObjectID: strings.Repeat("cd", 32),
			Size:        4,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)
		err = renter.ImportObjectToSpace(context.Background(), 2, "sia", []byte("unsealed.dat"))
		require.Error(tb, err)
		assert.True(tb, core.IsRenterErrorType(err, core.ErrKeyRenterObjectNotImportable),
			"empty sealed_data must surface the typed error, got %v", err)

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:   "sia",
			Bucket:     "sia",
			ObjectKey:  "staged.dat",
			StagingKey: "staging/0",
			Size:       2,
			Status:     models.RenterObjectStatusStaged,
		}).Error)
		err = renter.ImportObjectToSpace(context.Background(), 2, "sia", []byte("staged.dat"))
		require.Error(tb, err)
		assert.True(tb, core.IsRenterErrorType(err, core.ErrKeyRenterObjectNotImportable),
			"staged row must surface the typed error, got %v", err)

		assert.Empty(tb, handleUser2.PinnedObjs, "no pin may be attempted without a sealed record")
		var rows int64
		require.NoError(tb, ctx.DB().Model(&models.RenterObject{}).Count(&rows).Error)
		assert.EqualValues(tb, 2, rows, "failed imports must not mutate renter_objects")
	}, opt)
}

// TestImportObjectToSpace_CorruptSealedData_NotImportable proves a payload that does not
// parse reports as absent from the probe, so a caller uploads instead of taking an import
// branch that cannot succeed, and no space is provisioned for it.
func TestImportObjectToSpace_CorruptSealedData_NotImportable(t *testing.T) {
	slabSize := int64(1024)
	renter, _, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    "sia",
			Bucket:      "sia",
			ObjectKey:   "corrupt.dat",
			SiaObjectID: strings.Repeat("ef", 32),
			SealedData:  datatypes.JSON([]byte(`{"encryptedDataKey":`)),
			Size:        8,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		stored, err := renter.ObjectStored(context.Background(), "sia", []byte("corrupt.dat"))
		require.NoError(tb, err)
		assert.False(tb, stored, "a payload that does not parse must report as not stored")

		err = renter.ImportObjectToSpace(context.Background(), 1, "sia", []byte("corrupt.dat"))
		require.Error(tb, err)
		assert.True(tb, core.IsRenterErrorType(err, core.ErrKeyRenterObjectNotImportable),
			"corrupt payload must surface the typed error, got %v", err)

		var spaces int64
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Count(&spaces).Error)
		assert.Zero(tb, spaces, "a corrupt record must not provision a space")
	}, opt)
}

// TestImportObjectToSpace_RequiresUserIdentity proves the identity guard fires
// before any space provisioning: userID 0 has no destination space.
func TestImportObjectToSpace_RequiresUserIdentity(t *testing.T) {
	slabSize := int64(1024)
	renter, _, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "guarded.dat")

		err := renter.ImportObjectToSpace(context.Background(), 0, "sia", []byte("guarded.dat"))
		assert.ErrorIs(tb, err, core.ErrUploadUserRequired)

		var spaces int64
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Count(&spaces).Error)
		assert.Zero(tb, spaces, "the guard must fire before EnsureSpace provisions a row")
	}, opt)
}

// TestObjectStored_StoredVsAbsent proves the probe distinguishes importable sealed
// records from absent, unsealed, and staged rows.
func TestObjectStored_StoredVsAbsent(t *testing.T) {
	slabSize := int64(1024)
	renter, _, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "sealed.dat")

		stored, err := renter.ObjectStored(context.Background(), "sia", []byte("sealed.dat"))
		require.NoError(tb, err)
		assert.True(tb, stored, "a sealed uploaded record must report as stored")

		absent, err := renter.ObjectStored(context.Background(), "sia", []byte("no-such.dat"))
		require.NoError(tb, err)
		assert.False(tb, absent, "an unknown key must report as absent")

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:    "sia",
			Bucket:      "sia",
			ObjectKey:   "unsealed.dat",
			SiaObjectID: strings.Repeat("cd", 32),
			Size:        1,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:   "sia",
			Bucket:     "sia",
			ObjectKey:  "staged.dat",
			StagingKey: "staging/9",
			Size:       1,
			Status:     models.RenterObjectStatusStaged,
		}).Error)

		unsealed, err := renter.ObjectStored(context.Background(), "sia", []byte("unsealed.dat"))
		require.NoError(tb, err)
		assert.False(tb, unsealed, "empty sealed_data must not count as a stored record")

		staged, err := renter.ObjectStored(context.Background(), "sia", []byte("staged.dat"))
		require.NoError(tb, err)
		assert.False(tb, staged, "staged rows have no sealed record yet")
	}, opt)
}
