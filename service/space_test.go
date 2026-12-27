package service_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"

	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	"go.lumeweb.com/portal/db/models"
	svcTesting "go.lumeweb.com/portal/service/testing"
)

// testSpaceKeys are deterministic key material for the mocked CreateSpace.
var (
	testSpaceSeed = func() (s [32]byte) {
		for i := range s {
			s[i] = byte(i + 1)
		}
		return
	}()
	testSpacePublicKey = func() (p [32]byte) {
		for i := range p {
			p[i] = byte(0x80 + i)
		}
		return
	}()
)

// TestEnsureSpace_Idempotent_MockedSDK proves that two calls for the same
// (user, protocol) produce exactly one CreateSpace invocation and one registry
// row with the fork's key material persisted hex-encoded. A different protocol
// provisions a second space and row.
func TestEnsureSpace_Idempotent_MockedSDK(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)
	mockSDK.CreatedSeed = testSpaceSeed
	mockSDK.CreatedPublicKey = testSpacePublicKey

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		first, err := renter.EnsureSpace(context.Background(), 42, "sia")
		require.NoError(tb, err)
		require.NotNil(tb, first)

		second, err := renter.EnsureSpace(context.Background(), 42, "sia")
		require.NoError(tb, err)
		require.NotNil(tb, second)

		// Exactly one CreateSpace call and one row.
		assert.Equal(tb, 1, mockSDK.CreateSpaceCalls, "second EnsureSpace must not re-create the space")
		var rows []models.SpaceRegistry
		require.NoError(tb, ctx.DB().Where("user_id = ?", 42).Find(&rows).Error)
		require.Len(tb, rows, 1)

		assert.Equal(tb, first.ID, second.ID)
		assert.Equal(tb, uint(42), first.UserID)
		assert.Equal(tb, "sia", first.Protocol)
		assert.Equal(tb, models.SpaceRegistryStatusActive, first.Status)
		assert.Equal(tb, hex.EncodeToString(testSpacePublicKey[:]), first.SpacePublicKey)
		assert.Equal(tb, hex.EncodeToString(testSpaceSeed[:]), first.SpaceKeySeed)

		// The blob is indexer-visible: user id must never appear in it.
		assert.Equal(tb, "sia", mockSDK.LastSpaceName)
		assert.Contains(tb, string(mockSDK.LastSpaceMetadata), `"v":1`)
		assert.Contains(tb, string(mockSDK.LastSpaceMetadata), `"protocol":"sia"`)
		assert.NotContains(tb, string(mockSDK.LastSpaceMetadata), "user_id")

		// A different protocol gets its own space and row.
		other, err := renter.EnsureSpace(context.Background(), 42, "ipfs")
		require.NoError(tb, err)
		assert.Equal(tb, 2, mockSDK.CreateSpaceCalls)
		assert.NotEqual(tb, first.ID, other.ID)
		var count int64
		require.NoError(tb, ctx.DB().Model(&models.SpaceRegistry{}).Where("user_id = ?", 42).Count(&count).Error)
		assert.EqualValues(tb, 2, count)
	}, opt)
}

// TestEnsureSpace_DuplicateInsertRace_RefetchesWinner deterministically
// exercises the concurrent-first-call path: the mocked CreateSpace inserts a
// competing registry row (simulating another caller that won the unique
// (user_id, protocol) insert), so the service's own insert hits the duplicate
// key violation and must re-fetch and return the winner's row instead of
// erroring or creating a second row.
func TestEnsureSpace_DuplicateInsertRace_RefetchesWinner(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)
	mockSDK.CreatedSeed = testSpaceSeed
	mockSDK.CreatedPublicKey = testSpacePublicKey

	winnerSeed := [32]byte{}
	for i := range winnerSeed {
		winnerSeed[i] = byte(0xf0 + i)
	}

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		mockSDK.CreateSpaceHook = func(name string, _ []byte) {
			// Simulate the concurrent winner inserting its row first.
			winner := models.SpaceRegistry{
				UserID:         42,
				Protocol:       "sia",
				SpacePublicKey: hex.EncodeToString(testSpacePublicKey[:]),
				SpaceKeySeed:   hex.EncodeToString(winnerSeed[:]),
				Status:         models.SpaceRegistryStatusActive,
			}
			require.NoError(tb, ctx.DB().Create(&winner).Error)
		}

		got, err := renter.EnsureSpace(context.Background(), 42, "sia")
		require.NoError(tb, err)
		require.NotNil(tb, got)

		assert.Equal(tb, 1, mockSDK.CreateSpaceCalls)
		var rows []models.SpaceRegistry
		require.NoError(tb, ctx.DB().Where("user_id = ?", 42).Find(&rows).Error)
		require.Len(tb, rows, 1, "unique (user_id, protocol) must settle on exactly one row")
		assert.Equal(tb, hex.EncodeToString(winnerSeed[:]), got.SpaceKeySeed,
			"the loser of the race returns the winner's row, not its own key material")
	}, opt)
}

// TestUploadObjectMultipart_SpaceDestination_EndToEnd walks the full mocked
// flow: EnsureSpace → space-destination multipart upload (packed through the
// space handle, pinned through the space) → fetch object → download → delete →
// object events. It also proves the legacy account pin path is not used and
// small objects bypass staging for space destinations (the packing loop would
// upload them via the account SDK, i.e. to the wrong destination).
func TestUploadObjectMultipart_SpaceDestination_EndToEnd(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, mockStaging, opt := withRenterServiceAndMocks(slabSize)
	mockSDK.CreatedSeed = testSpaceSeed
	mockSDK.CreatedPublicKey = testSpacePublicKey

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		space, err := renter.EnsureSpace(context.Background(), 7, "sia")
		require.NoError(tb, err)
		require.Equal(tb, 1, mockSDK.CreateSpaceCalls)

		content := []byte("hello shared space")
		spaceHandle := &svcTesting.MockSpaceHandle{
			Objects:      map[types.Hash256]*sdk.Object{},
			DownloadData: content,
			EventsResult: []sdk.ObjectEvent{{ID: types.Hash256{}}},
		}
		mockSDK.SpaceHandle = spaceHandle

		params := spaceUploadParams(space, "sia", "greeting.dat", uint64(len(content)), content)
		require.NoError(tb, renter.UploadObjectMultipart(context.Background(), params))

		// The space handle opened with the registry's seed.
		require.Len(tb, mockSDK.SharedSpaceSeeds, 1)
		assert.Equal(tb, testSpaceSeed, mockSDK.SharedSpaceSeeds[0])

		// Packed upload + pin went through the SPACE handle, not the account SDK.
		require.NotNil(tb, spaceHandle.Upload)
		assert.Equal(tb, [][]byte{content}, spaceHandle.Upload.AddedData)
		assert.Equal(tb, 1, spaceHandle.Upload.FinalizeCount)
		assert.Len(tb, spaceHandle.PinnedObjs, 1)
		assert.Empty(tb, mockSDK.PinnedObjs, "legacy account pin must not be used for space destinations")

		// Nothing was staged (packing loop would upload via the account SDK).
		assert.Empty(tb, mockStaging.Data)

		// renter_objects tracking still works.
		var siaObj models.RenterObject
		require.NoError(tb, ctx.DB().Where("protocol = ? AND object_key = ?", "sia", "greeting.dat").First(&siaObj).Error)
		assert.Equal(tb, models.RenterObjectStatusUploaded, siaObj.Status)
		assert.Equal(tb, int64(len(content)), siaObj.Size)
		require.NotEmpty(tb, siaObj.SiaObjectID)

		// Mock objects carry zero IDs (sdk.NewEmptyObject), so use the pinned
		// object's actual ID.
		pinned := spaceHandle.PinnedObjs[0]
		objID := pinned.ID()
		fetchedObj, err := spaceHandle.Object(context.Background(), objID)
		require.NoError(tb, err)
		require.NotNil(tb, fetchedObj)

		handle, err := mockSDK.SharedSpace(context.Background(), testSpaceSeed)
		require.NoError(tb, err)
		rc, err := handle.Download(context.Background(), fetchedObj)
		require.NoError(tb, err)
		downloaded, err := io.ReadAll(rc)
		require.NoError(tb, err)
		require.NoError(tb, rc.Close())
		assert.Equal(tb, content, downloaded)

		require.NoError(tb, handle.DeleteObject(context.Background(), objID))
		assert.Equal(tb, []types.Hash256{objID}, spaceHandle.DeletedIDs)

		events, err := handle.ObjectEvents(context.Background(), sdk.EventCursor{}, 10)
		require.NoError(tb, err)
		assert.Len(tb, events, 1)
		assert.Equal(tb, 10, spaceHandle.EventsLimit)
	}, opt)
}

// TestUploadObjectMultipart_SpaceDestination_LargeDirect covers the large-object
// branch (size >= slabSize) through the space handle, mirroring the legacy
// direct-upload test.
func TestUploadObjectMultipart_SpaceDestination_LargeDirect(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)
	mockSDK.CreatedSeed = testSpaceSeed
	mockSDK.CreatedPublicKey = testSpacePublicKey

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		space, err := renter.EnsureSpace(context.Background(), 7, "sia")
		require.NoError(tb, err)

		data := bytes.Repeat([]byte("z"), int(slabSize*2))
		mockSDK.SpaceHandle = &svcTesting.MockSpaceHandle{
			Objects: map[types.Hash256]*sdk.Object{},
		}
		params := spaceUploadParams(space, "sia", "big.dat", uint64(len(data)), data)
		require.NoError(tb, renter.UploadObjectMultipart(context.Background(), params))

		require.NotNil(tb, mockSDK.SpaceHandle.Upload)
		assert.Equal(tb, [][]byte{data}, mockSDK.SpaceHandle.Upload.AddedData)
		assert.Len(tb, mockSDK.SpaceHandle.PinnedObjs, 1)
		assert.Empty(tb, mockSDK.PinnedObjs)
	}, opt)
}

// spaceUploadParams builds MultipartUploadParams with the space destination set.
func spaceUploadParams(space *models.SpaceRegistry, bucket, fileName string, size uint64, data []byte) *core.MultipartUploadParams {
	return &core.MultipartUploadParams{
		ReaderFactory: func(start, end uint) (io.ReadCloser, error) {
			if start > uint(len(data)) {
				return nil, io.EOF
			}
			rust := data[start:]
			if int(end) < len(rust) {
				rust = rust[:end]
			}
			return io.NopCloser(bytes.NewReader(rust)), nil
		},
		Bucket:   bucket,
		FileName: fileName,
		Size:     size,
		Space:    space,
	}
}
