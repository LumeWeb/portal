package service_test

import (
	"context"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	"go.lumeweb.com/portal/db/models"
	indexd "go.lumeweb.com/portal/service/internal/indexd"
	svcTesting "go.lumeweb.com/portal/service/testing"
)

// fixtureObjectID builds the types.Hash256 key that a ledger SiaObjectID fixture maps to.
func fixtureObjectID(tb coreTesting.TB, idHex string) types.Hash256 {
	raw, err := hex.DecodeString(idHex)
	require.NoError(tb, err)
	var id types.Hash256
	copy(id[:], raw)
	return id
}

// TestObjectExistsInSpace_PresentInSpace proves a ledger row whose Sia object is already
// pinned into the user's space reports as present, with no pin and no provisioning.
func TestObjectExistsInSpace_PresentInSpace(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "exists-present.dat")
		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &svcTesting.MockSpaceHandle{
			Objects: map[types.Hash256]*sdk.Object{fixtureObjectID(tb, strings.Repeat("ab", 32)): sdk.NewEmptyObject()},
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		exists, err := renter.ObjectExistsInSpace(context.Background(), 1, "sia", []byte("exists-present.dat"))
		require.NoError(tb, err)
		assert.True(tb, exists, "an object pinned in the user's space must report as present")

		assert.Empty(tb, handle.PinnedObjs, "the check must never pin")
		assert.Zero(tb, mockSDK.CreateSpaceCalls, "the check must never provision a space")
	}, opt)
}

// TestObjectExistsInSpace_NoRowOrStaged_AbsentWithoutNetwork proves the absent cases that
// resolve before any space lookup: a missing ledger row and a staged row with no Sia
// object ID both report absent without touching the SDK.
func TestObjectExistsInSpace_NoRowOrStaged_AbsentWithoutNetwork(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:   "sia",
			Bucket:     "sia",
			ObjectKey:  "exists-staged.dat",
			StagingKey: "staging/0",
			Size:       2,
			Status:     models.RenterObjectStatusStaged,
		}).Error)

		staged, err := renter.ObjectExistsInSpace(context.Background(), 1, "sia", []byte("exists-staged.dat"))
		require.NoError(tb, err)
		assert.False(tb, staged, "a staged row has no space membership yet")

		missing, err := renter.ObjectExistsInSpace(context.Background(), 1, "sia", []byte("exists-missing.dat"))
		require.NoError(tb, err)
		assert.False(tb, missing, "an unknown key must report as absent")

		assert.Empty(tb, mockSDK.SharedSpaceSeeds, "no space handle may be opened without a ledger id")
		assert.Nil(tb, mockSDK.SpaceHandle, "SharedSpace must never be reached on the staged or missing paths")
	}, opt)
}

// TestObjectExistsInSpace_NoSpaceRow_AbsentWithoutProvisioning proves a ledger row for a
// user with no registry row reports absent, and the lookup never provisions: EnsureSpace
// would create a renter_spaces row and call CreateSpace, so both must stay untouched.
func TestObjectExistsInSpace_NoSpaceRow_AbsentWithoutProvisioning(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "exists-nospace.dat")

		exists, err := renter.ObjectExistsInSpace(context.Background(), 7, "sia", []byte("exists-nospace.dat"))
		require.NoError(tb, err)
		assert.False(tb, exists, "a user with no space for the protocol must report as absent")

		var spaces int64
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Count(&spaces).Error)
		assert.Zero(tb, spaces, "the check must not provision a registry row")
		assert.Zero(tb, mockSDK.CreateSpaceCalls, "EnsureSpace must never be invoked by the check")
		assert.Empty(tb, mockSDK.SharedSpaceSeeds, "no space handle may be opened without a registry row")
	}, opt)
}

// TestObjectExistsInSpace_HandleNotFound_Absent proves the not-found branch:
// a space that does not hold the object reports absent, and the check never falls back
// to pinning.
func TestObjectExistsInSpace_HandleNotFound_Absent(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "exists-absent.dat")
		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &svcTesting.MockSpaceHandle{Objects: map[types.Hash256]*sdk.Object{}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		exists, err := renter.ObjectExistsInSpace(context.Background(), 1, "sia", []byte("exists-absent.dat"))
		require.NoError(tb, err)
		assert.False(tb, exists, "an object missing from the space must report as absent")

		assert.Empty(tb, handle.PinnedObjs, "a miss must never trigger a pin")
	}, opt)
}

// TestObjectExistsInSpace_LookupError_ConservativeAndLogged proves a failing lookup reports
// conservative absence (callers fall back to fetch or import) and logs the miss instead
// of surfacing the error.
func TestObjectExistsInSpace_LookupError_ConservativeAndLogged(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "exists-error.dat")
		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &svcTesting.MockSpaceHandle{
			Objects:   map[types.Hash256]*sdk.Object{},
			ObjectErr: errors.New("lookup failed"),
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		observed, logs := observer.New(zapcore.DebugLevel)
		renter.SetLogger(&core.Logger{Logger: zap.New(observed)})

		exists, err := renter.ObjectExistsInSpace(context.Background(), 1, "sia", []byte("exists-error.dat"))
		require.NoError(tb, err, "a lookup error must not surface as a call failure")
		assert.False(tb, exists, "a lookup error must report conservative absence")

		assert.NotEmpty(tb, logs.FilterMessage("space object lookup miss").All(), "the lookup miss must be logged")
		assert.Empty(tb, handle.PinnedObjs, "a lookup error must never trigger a pin")
	}, opt)
}

// batchIDPresent, batchIDAbsent, and batchIDBroken are distinct hex Sia object IDs used as
// per-key fixtures: the first lives in the mocked space, the second does not, the third fails.
var (
	batchIDPresent = strings.Repeat("ab", 32)
	batchIDAbsent  = strings.Repeat("cd", 32)
	batchIDBroken  = strings.Repeat("ef", 32)
)

// recordingSpaceHandle records every fetched ID in call order and fails the IDs listed in
// errByID, delegating other lookups to the embedded MockSpaceHandle. It lets batch tests
// observe handle reuse without changing shared mocks.
type recordingSpaceHandle struct {
	svcTesting.MockSpaceHandle
	errByID    map[types.Hash256]error
	fetchedIDs []types.Hash256
}

func (h *recordingSpaceHandle) Object(ctx context.Context, id types.Hash256) (*sdk.Object, error) {
	h.fetchedIDs = append(h.fetchedIDs, id)
	if err, ok := h.errByID[id]; ok {
		return nil, err
	}
	return h.MockSpaceHandle.Object(ctx, id)
}

// insertLedgerRowWithID persists a renter_objects ledger row carrying the given hex Sia object
// ID. The check reads only Protocol, ObjectKey, and SiaObjectID, so no sealed data is needed.
func insertLedgerRowWithID(tb coreTesting.TB, ctx coreTesting.TestContext, objectKey string, idHex string) {
	require.NoError(tb, ctx.DB().Create(&models.RenterObject{
		Protocol:    "sia",
		Bucket:      "sia",
		ObjectKey:   objectKey,
		SiaObjectID: idHex,
		Size:        10,
		Status:      models.RenterObjectStatusUploaded,
	}).Error)
}

// TestObjectsExistInSpace_MixedVerdicts_MatchSingleResults proves a batch returns the same
// per-key verdicts that N single checks give: present, absent from the space, staged, and
// no-ledger-row keys each resolve independently within one call.
func TestObjectsExistInSpace_MixedVerdicts_MatchSingleResults(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "batch-present.dat")
		insertLedgerRowWithID(tb, ctx, "batch-absent.dat", batchIDAbsent)
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:   "sia",
			Bucket:     "sia",
			ObjectKey:  "batch-staged.dat",
			StagingKey: "staging/0",
			Size:       2,
			Status:     models.RenterObjectStatusStaged,
		}).Error)

		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &recordingSpaceHandle{
			MockSpaceHandle: svcTesting.MockSpaceHandle{
				Objects: map[types.Hash256]*sdk.Object{fixtureObjectID(tb, batchIDPresent): sdk.NewEmptyObject()},
			},
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		objectKeys := [][]byte{
			[]byte("batch-present.dat"),
			[]byte("batch-absent.dat"),
			[]byte("batch-staged.dat"),
			[]byte("batch-missing.dat"),
		}
		results, err := renter.ObjectsExistInSpace(context.Background(), 1, "sia", objectKeys)
		require.NoError(tb, err)
		assert.Equal(tb, []bool{true, false, false, false}, results,
			"batch verdicts must match the per-key expectations")

		for i, objectKey := range objectKeys {
			single, singleErr := renter.ObjectExistsInSpace(context.Background(), 1, "sia", objectKey)
			require.NoError(tb, singleErr)
			assert.Equal(tb, results[i], single, "batch and single checks must agree on %q", string(objectKey))
		}

		assert.Empty(tb, handle.PinnedObjs, "the batch check must never pin")
		assert.Zero(tb, mockSDK.CreateSpaceCalls, "the batch check must never provision a space")
	}, opt)
}

// TestObjectsExistInSpace_NoSpaceRow_AllFalseWithoutProvisioning proves a user with no registry
// row gets all-false verdicts, and the batch never provisions or opens a handle.
func TestObjectsExistInSpace_NoSpaceRow_AllFalseWithoutProvisioning(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "batch-nospace-a.dat")
		insertLedgerRowWithID(tb, ctx, "batch-nospace-b.dat", batchIDAbsent)

		objectKeys := [][]byte{[]byte("batch-nospace-a.dat"), []byte("batch-nospace-b.dat")}
		results, err := renter.ObjectsExistInSpace(context.Background(), 7, "sia", objectKeys)
		require.NoError(tb, err)
		assert.Equal(tb, []bool{false, false}, results, "a user with no space must report all absent")

		var spaces int64
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Count(&spaces).Error)
		assert.Zero(tb, spaces, "the batch must not provision a registry row")
		assert.Zero(tb, mockSDK.CreateSpaceCalls, "EnsureSpace must never be invoked by the batch")
		assert.Empty(tb, mockSDK.SharedSpaceSeeds, "no space handle may be opened without a registry row")
	}, opt)
}

// TestObjectsExistInSpace_LookupError_OnlyThatEntryFalse proves a failing lookup skips only its own
// key: the other entries keep their verdicts and the batch call itself succeeds.
func TestObjectsExistInSpace_LookupError_OnlyThatEntryFalse(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "batch-ok.dat")
		insertLedgerRowWithID(tb, ctx, "batch-broken.dat", batchIDBroken)
		insertLedgerRowWithID(tb, ctx, "batch-miss.dat", batchIDAbsent)

		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &recordingSpaceHandle{
			MockSpaceHandle: svcTesting.MockSpaceHandle{
				Objects: map[types.Hash256]*sdk.Object{fixtureObjectID(tb, batchIDPresent): sdk.NewEmptyObject()},
			},
			errByID: map[types.Hash256]error{
				fixtureObjectID(tb, batchIDBroken): errors.New("lookup failed"),
			},
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		objectKeys := [][]byte{[]byte("batch-ok.dat"), []byte("batch-broken.dat"), []byte("batch-miss.dat")}
		results, err := renter.ObjectsExistInSpace(context.Background(), 1, "sia", objectKeys)
		require.NoError(tb, err, "one bad CID must not sink the batch")
		assert.Equal(tb, []bool{true, false, false}, results,
			"only the lookup-error entry may report absent")

		assert.Len(tb, handle.fetchedIDs, 3, "every ledger row must still be checked")
		assert.Empty(tb, handle.PinnedObjs, "a lookup error must never trigger a pin")
	}, opt)
}

// TestObjectsExistInSpace_CorruptSiaObjectID_ReportsFalseForThatKeyOnly proves a ledger row
// carrying an unparseable Sia object ID reports false for that key only and never reaches the
// space handle, while healthy keys in the same batch keep their verdicts.
func TestObjectsExistInSpace_CorruptSiaObjectID_ReportsFalseForThatKeyOnly(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "batch-ok.dat")
		insertLedgerRowWithID(tb, ctx, "batch-corrupt.dat", "zz-not-hex")

		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &recordingSpaceHandle{
			MockSpaceHandle: svcTesting.MockSpaceHandle{
				Objects: map[types.Hash256]*sdk.Object{fixtureObjectID(tb, batchIDPresent): sdk.NewEmptyObject()},
			},
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		objectKeys := [][]byte{[]byte("batch-ok.dat"), []byte("batch-corrupt.dat")}
		results, err := renter.ObjectsExistInSpace(context.Background(), 1, "sia", objectKeys)
		require.NoError(tb, err, "one corrupt row must not sink the batch")
		assert.Equal(tb, []bool{true, false}, results,
			"only the unparseable ledger ID may report absent")

		assert.Len(tb, handle.fetchedIDs, 1, "a corrupt ledger ID must never reach the space handle")
		assert.Empty(tb, handle.PinnedObjs, "a corrupt row must never trigger a pin")
	}, opt)
}

// TestObjectsExistInSpace_BatchWork_HappensOncePerBatch proves the batch opens the user's space
// handle exactly once and reuses it for every CID lookup; a per-key regression would re-open
// the handle per key and fail the seed count assertion.
func TestObjectsExistInSpace_BatchWork_HappensOncePerBatch(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "batch-one.dat")
		insertLedgerRowWithID(tb, ctx, "batch-two.dat", batchIDAbsent)
		insertLedgerRowWithID(tb, ctx, "batch-three.dat", batchIDBroken)

		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &recordingSpaceHandle{
			MockSpaceHandle: svcTesting.MockSpaceHandle{
				Objects: map[types.Hash256]*sdk.Object{
					fixtureObjectID(tb, batchIDPresent): sdk.NewEmptyObject(),
					fixtureObjectID(tb, batchIDAbsent):  sdk.NewEmptyObject(),
					fixtureObjectID(tb, batchIDBroken):  sdk.NewEmptyObject(),
				},
			},
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		objectKeys := [][]byte{[]byte("batch-one.dat"), []byte("batch-two.dat"), []byte("batch-three.dat")}
		results, err := renter.ObjectsExistInSpace(context.Background(), 1, "sia", objectKeys)
		require.NoError(tb, err)
		assert.Equal(tb, []bool{true, true, true}, results)

		assert.Len(tb, mockSDK.SharedSpaceSeeds, 1, "exactly one space-handle open per batch")
		assert.Equal(tb, importSeedUser1, mockSDK.SharedSpaceSeeds[0], "the handle must open the user's seed")
		assert.Len(tb, handle.fetchedIDs, 3, "one lookup per CID over the reused handle")
	}, opt)
}

// TestObjectsExistInSpace_EmptyKeys_NoWork proves an empty batch is a deliberate no-op: an empty
// verdict slice with no space provisioning and no handle open. This is the chosen semantics for
// len(objectKeys) == 0; ensureSDK is also skipped.
func TestObjectsExistInSpace_EmptyKeys_NoWork(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "batch-unused.dat")
		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)

		results, err := renter.ObjectsExistInSpace(context.Background(), 1, "sia", [][]byte{})
		require.NoError(tb, err)
		assert.Empty(tb, results, "an empty batch must return an empty verdict slice")

		assert.Zero(tb, mockSDK.CreateSpaceCalls, "an empty batch must not provision a space")
		assert.Empty(tb, mockSDK.SharedSpaceSeeds, "no space handle may be opened for an empty batch")
	}, opt)
}

// TestObjectsExistInSpace_LargeKeySlice_ChunksAccumulateVerdicts proves that ledger rows from
// every chunk survive a batch spanning several chunks: rows seeded in an earlier chunk and in
// the last chunk both resolve, and keys without rows report absent.
func TestObjectsExistInSpace_LargeKeySlice_ChunksAccumulateVerdicts(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		insertLedgerRowWithID(tb, ctx, "chunk-600.dat", batchIDPresent)
		insertLedgerRowWithID(tb, ctx, "chunk-1000.dat", batchIDPresent)
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{
			importSeedUser1: &recordingSpaceHandle{
				MockSpaceHandle: svcTesting.MockSpaceHandle{
					Objects: map[types.Hash256]*sdk.Object{
						fixtureObjectID(tb, batchIDPresent): sdk.NewEmptyObject(),
					},
				},
			},
		}

		keyCount := 1001 // spans the 500-key query chunk boundary
		objectKeys := make([][]byte, 0, keyCount)
		for i := range keyCount {
			objectKeys = append(objectKeys, []byte("chunk-"+strconv.Itoa(i)+".dat"))
		}
		results, err := renter.ObjectsExistInSpace(context.Background(), 1, "sia", objectKeys)
		require.NoError(tb, err)
		assert.Len(tb, results, keyCount)
		assert.True(tb, results[600], "a row in an earlier chunk must survive accumulation")
		assert.True(tb, results[1000], "a row in the last chunk must resolve")
		for i, present := range results {
			if i == 600 || i == 1000 {
				continue
			}
			assert.False(tb, present, "keys without ledger rows report absent")
		}
	}, opt)
}
