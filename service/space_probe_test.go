package service_test

import (
	"context"
	"encoding/hex"
	"errors"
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

// probeObjectID builds the types.Hash256 probe key a ledger SiaObjectID fixture maps to.
func probeObjectID(tb coreTesting.TB, idHex string) types.Hash256 {
	raw, err := hex.DecodeString(idHex)
	require.NoError(tb, err)
	var id types.Hash256
	copy(id[:], raw)
	return id
}

// TestSpaceObjectExists_PresentInSpace proves a ledger row whose Sia object is already
// pinned into the user's space reports as present, with no pin and no provisioning.
func TestSpaceObjectExists_PresentInSpace(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "probe-present.dat")
		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &svcTesting.MockSpaceHandle{
			Objects: map[types.Hash256]*sdk.Object{probeObjectID(tb, strings.Repeat("ab", 32)): sdk.NewEmptyObject()},
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		exists, err := renter.SpaceObjectExists(context.Background(), 1, "sia", []byte("probe-present.dat"))
		require.NoError(tb, err)
		assert.True(tb, exists, "an object pinned in the user's space must report as present")

		assert.Empty(tb, handle.PinnedObjs, "the probe must never pin")
		assert.Zero(tb, mockSDK.CreateSpaceCalls, "the probe must never provision a space")
	}, opt)
}

// TestSpaceObjectExists_NoRowOrStaged_AbsentWithoutNetwork proves the absent cases that
// resolve before any space lookup: a missing ledger row and a staged row with no Sia
// object ID both report absent without touching the SDK.
func TestSpaceObjectExists_NoRowOrStaged_AbsentWithoutNetwork(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:   "sia",
			Bucket:     "sia",
			ObjectKey:  "probe-staged.dat",
			StagingKey: "staging/0",
			Size:       2,
			Status:     models.RenterObjectStatusStaged,
		}).Error)

		staged, err := renter.SpaceObjectExists(context.Background(), 1, "sia", []byte("probe-staged.dat"))
		require.NoError(tb, err)
		assert.False(tb, staged, "a staged row has no space membership yet")

		missing, err := renter.SpaceObjectExists(context.Background(), 1, "sia", []byte("probe-missing.dat"))
		require.NoError(tb, err)
		assert.False(tb, missing, "an unknown key must report as absent")

		assert.Empty(tb, mockSDK.SharedSpaceSeeds, "no space handle may be opened without a ledger id")
		assert.Nil(tb, mockSDK.SpaceHandle, "SharedSpace must never be reached on the staged or missing paths")
	}, opt)
}

// TestSpaceObjectExists_NoSpaceRow_AbsentWithoutProvisioning proves a ledger row for a
// user with no registry row reports absent, and the lookup never provisions: EnsureSpace
// would create a renter_spaces row and call CreateSpace, so both must stay untouched.
func TestSpaceObjectExists_NoSpaceRow_AbsentWithoutProvisioning(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "probe-nospace.dat")

		exists, err := renter.SpaceObjectExists(context.Background(), 7, "sia", []byte("probe-nospace.dat"))
		require.NoError(tb, err)
		assert.False(tb, exists, "a user with no space for the protocol must report as absent")

		var spaces int64
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Count(&spaces).Error)
		assert.Zero(tb, spaces, "the probe must not provision a registry row")
		assert.Zero(tb, mockSDK.CreateSpaceCalls, "EnsureSpace must never be invoked by the probe")
		assert.Empty(tb, mockSDK.SharedSpaceSeeds, "no space handle may be opened without a registry row")
	}, opt)
}

// TestSpaceObjectExists_HandleNotFound_Absent proves the not-found branch of the probe:
// a space that does not hold the object reports absent, and the probe never falls back
// to pinning.
func TestSpaceObjectExists_HandleNotFound_Absent(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "probe-absent.dat")
		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &svcTesting.MockSpaceHandle{Objects: map[types.Hash256]*sdk.Object{}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		exists, err := renter.SpaceObjectExists(context.Background(), 1, "sia", []byte("probe-absent.dat"))
		require.NoError(tb, err)
		assert.False(tb, exists, "an object missing from the space must report as absent")

		assert.Empty(tb, handle.PinnedObjs, "a miss must never trigger a pin")
	}, opt)
}

// TestSpaceObjectExists_ProbeError_ConservativeAndLogged proves a failing probe reports
// conservative absence (callers fall back to fetch or import) and logs the miss instead
// of surfacing the error.
func TestSpaceObjectExists_ProbeError_ConservativeAndLogged(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "probe-error.dat")
		insertSpaceRow(tb, ctx, 1, "sia", importSeedUser1)
		handle := &svcTesting.MockSpaceHandle{
			Objects:   map[types.Hash256]*sdk.Object{},
			ObjectErr: errors.New("probe failed"),
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{importSeedUser1: handle}

		observed, logs := observer.New(zapcore.DebugLevel)
		renter.SetLogger(&core.Logger{Logger: zap.New(observed)})

		exists, err := renter.SpaceObjectExists(context.Background(), 1, "sia", []byte("probe-error.dat"))
		require.NoError(tb, err, "a probe error must not surface as a call failure")
		assert.False(tb, exists, "a probe error must report conservative absence")

		assert.NotEmpty(tb, logs.FilterMessage("space object probe miss").All(), "the probe miss must be logged")
		assert.Empty(tb, handle.PinnedObjs, "a probe error must never trigger a pin")
	}, opt)
}
