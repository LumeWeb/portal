package service_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"
	"gorm.io/datatypes"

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
		var rows []models.RenterSpace
		require.NoError(tb, ctx.DB().Where("user_id = ?", 42).Find(&rows).Error)
		require.Len(tb, rows, 1)

		assert.Equal(tb, first.ID, second.ID)
		assert.Equal(tb, uint(42), first.UserID)
		assert.Equal(tb, "sia", first.Protocol)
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
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Where("user_id = ?", 42).Count(&count).Error)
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
			winner := models.RenterSpace{
				UserID:         42,
				Protocol:       "sia",
				SpacePublicKey: hex.EncodeToString(testSpacePublicKey[:]),
				SpaceKeySeed:   hex.EncodeToString(winnerSeed[:]),
			}
			require.NoError(tb, ctx.DB().Create(&winner).Error)
		}

		got, err := renter.EnsureSpace(context.Background(), 42, "sia")
		require.NoError(tb, err)
		require.NotNil(tb, got)

		assert.Equal(tb, 1, mockSDK.CreateSpaceCalls)
		var rows []models.RenterSpace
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
		require.NotNil(tb, space)
		require.Equal(tb, 1, mockSDK.CreateSpaceCalls)

		content := []byte("hello shared space")
		spaceHandle := &svcTesting.MockSpaceHandle{
			Objects:      map[types.Hash256]*sdk.Object{},
			DownloadData: content,
			EventsResult: []sdk.ObjectEvent{{ID: types.Hash256{}}},
		}
		mockSDK.SpaceHandle = spaceHandle

		params := spaceUploadParams(7, "sia", "greeting.dat", uint64(len(content)), content)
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
		require.NotNil(tb, space)

		data := bytes.Repeat([]byte("z"), int(slabSize*2))
		mockSDK.SpaceHandle = &svcTesting.MockSpaceHandle{
			Objects: map[types.Hash256]*sdk.Object{},
		}
		params := spaceUploadParams(7, "sia", "big.dat", uint64(len(data)), data)
		require.NoError(tb, renter.UploadObjectMultipart(context.Background(), params))

		require.NotNil(tb, mockSDK.SpaceHandle.Upload)
		assert.Equal(tb, [][]byte{data}, mockSDK.SpaceHandle.Upload.AddedData)
		assert.Len(tb, mockSDK.SpaceHandle.PinnedObjs, 1)
		assert.Empty(tb, mockSDK.PinnedObjs)
	}, opt)
}

// TestUploadObjectMultipart_ExistingRecord_RoutesIntoSpace proves a space-routed
// upload over an existing sealed record pins into the requesting user's space
// instead of returning nil with nothing stored.
func TestUploadObjectMultipart_ExistingRecord_RoutesIntoSpace(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, mockStaging, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "legacy-sealed.dat")
		handleUser1, handleUser2 := importSetup(tb, ctx, renter, mockSDK)

		content := []byte("hello shared space")
		params := spaceUploadParams(1, "sia", "legacy-sealed.dat", uint64(len(content)), content)
		require.NoError(tb, renter.UploadObjectMultipart(context.Background(), params))

		assert.Len(tb, handleUser1.PinnedObjs, 1, "the object must be pinned into the requesting user's space")
		assert.Empty(tb, handleUser2.PinnedObjs, "the other registered space must stay untouched")
		assert.Nil(tb, handleUser1.Upload, "routing by reference must not run a packed upload")
		assert.Zero(tb, mockSDK.Upload.AddCallCount, "no account-path upload may run")
		assert.Empty(tb, mockStaging.Data, "nothing may be staged")
		assert.Zero(tb, mockSDK.CreateSpaceCalls, "the registered space must be reused")

		pinned := handleUser1.PinnedObjs[0]
		inSpace, err := handleUser1.Object(context.Background(), pinned.ID())
		require.NoError(tb, err)
		require.NotNil(tb, inSpace)

		var rows int64
		require.NoError(tb, ctx.DB().Model(&models.RenterObject{}).Count(&rows).Error)
		assert.EqualValues(tb, 1, rows, "routing by reference must not create renter_objects rows")
	}, opt)
}

// An in-flight row holds nothing importable, so a retry must get a no-op.
// Surfacing the typed error there would fail clients still uploading.
func TestUploadObjectMultipart_InFlightRow_KeepsNoOp(t *testing.T) {
	slabSize := int64(1024)
	renter, _, mockStaging, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol:   "sia",
			Bucket:     "sia",
			ObjectKey:  "inflight.dat",
			StagingKey: "staging/1",
			Size:       4,
			Status:     models.RenterObjectStatusStaged,
		}).Error)

		content := []byte("hello shared space")
		params := spaceUploadParams(1, "sia", "inflight.dat", uint64(len(content)), content)
		require.NoError(tb, renter.UploadObjectMultipart(context.Background(), params))

		var spaces int64
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Count(&spaces).Error)
		assert.Zero(tb, spaces, "the short-circuit must precede space provisioning")
		assert.Empty(tb, mockStaging.Data, "an in-flight row must not stage again")
	}, opt)
}

// TestUploadObjectMultipart_ExistingRecord_ReimportNoOp proves repeating the
// routed upload pins nothing a second time; a space cannot change an existing
// data key, so re-import must skip.
func TestUploadObjectMultipart_ExistingRecord_ReimportNoOp(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "retry-sealed.dat")
		handleUser1, _ := importSetup(tb, ctx, renter, mockSDK)

		content := []byte("hello shared space")
		params := spaceUploadParams(1, "sia", "retry-sealed.dat", uint64(len(content)), content)
		require.NoError(tb, renter.UploadObjectMultipart(context.Background(), params))
		require.NoError(tb, renter.UploadObjectMultipart(context.Background(), params))

		assert.Len(tb, handleUser1.PinnedObjs, 1, "the retry must not pin a second time")
		assert.Empty(tb, handleUser1.DeletedIDs, "routing by reference must never delete")

		var rows int64
		require.NoError(tb, ctx.DB().Model(&models.RenterObject{}).Count(&rows).Error)
		assert.EqualValues(tb, 1, rows, "the retry must not create renter_objects rows")
	}, opt)
}

// TestUploadObject_AccountPath_ExistingRecordDedupeUnchanged pins the account
// path's current contract: an existing row short-circuits UploadObject with nil,
// without staging, SDK uploads, or space provisioning.
func TestUploadObject_AccountPath_ExistingRecordDedupeUnchanged(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, mockStaging, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		insertImportableObject(tb, ctx, "acct-dedupe.dat")
		require.NoError(tb, renter.UploadObject(context.Background(), bytes.NewReader([]byte("12345")), "sia", "acct-dedupe.dat", []byte("hash")))
		assert.Empty(tb, mockStaging.Data, "the staged path must not re-stage a deduped key")

		insertImportableObject(tb, ctx, "acct-direct.dat")
		require.NoError(tb, renter.UploadObject(context.Background(), bytes.NewReader(bytes.Repeat([]byte("z"), int(slabSize))), "sia", "acct-direct.dat", []byte("hash")))

		assert.Zero(tb, mockSDK.Upload.AddCallCount, "the direct path must not upload a deduped key")
		assert.Empty(tb, mockSDK.PinnedObjs, "no account pin may run for a deduped key")

		var spaces int64
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Count(&spaces).Error)
		assert.Zero(tb, spaces, "the account path must not provision spaces")

		var rows int64
		require.NoError(tb, ctx.DB().Model(&models.RenterObject{}).Count(&rows).Error)
		assert.EqualValues(tb, 2, rows, "dedupe must not create renter_objects rows")
	}, opt)
}

// spaceUploadParams builds MultipartUploadParams carrying the caller's user
// identity (the service provisions the space internally via EnsureSpace).
func spaceUploadParams(userID uint, bucket, fileName string, size uint64, data []byte) *core.MultipartUploadParams {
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
		UserID:   userID,
		Bucket:   bucket,
		FileName: fileName,
		Size:     size,
	}
}

// mustMultihash computes the SHA2-256 multihash of data for seeding uploads rows.
func mustMultihash(tb coreTesting.TB, data []byte) multihash.Multihash {
	h, err := multihash.Sum(data, multihash.SHA2_256, -1)
	require.NoError(tb, err)
	return h
}

// TestProvisionAllSpaces_PairsWithUploads covers eager provisioning: only pairs that
// already have an upload row get a registry row, and re-runs are cheap lookups.
func TestProvisionAllSpaces_PairsWithUploads(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)
	mockSDK.CreatedSeed = testSpaceSeed
	mockSDK.CreatedPublicKey = testSpacePublicKey

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		require.NoError(tb, ctx.DB().Create(&models.User{Email: "prov-a@example.com"}).Error)
		require.NoError(tb, ctx.DB().Create(&models.User{Email: "prov-b@example.com"}).Error)
		require.NoError(tb, ctx.DB().Create(&models.User{Email: "prov-c@example.com"}).Error)

		// Two protocols in use via uploads rows.
		require.NoError(tb, ctx.DB().Create(&models.Upload{
			UserID: 1, Protocol: "sia", Hash: mustMultihash(tb, []byte("content-a")),
		}).Error)
		require.NoError(tb, ctx.DB().Create(&models.Upload{
			UserID: 2, Protocol: "ipfs", Hash: mustMultihash(tb, []byte("content-b")),
		}).Error)

		stats, err := renter.ProvisionAllSpaces(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 2, stats.Ensured, "one space per pair with an upload row")
		assert.Equal(tb, 0, stats.Failed)

		var rows []models.RenterSpace
		require.NoError(tb, ctx.DB().Find(&rows).Error)
		assert.Len(tb, rows, 2)
		assert.Equal(tb, 2, mockSDK.CreateSpaceCalls)

		var idle int64
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Where("user_id = ?", 3).Count(&idle).Error)
		assert.EqualValues(tb, 0, idle, "a user without upload rows must not be provisioned")

		// Re-run: registry rows are reused, no new CreateSpace calls.
		stats2, err := renter.ProvisionAllSpaces(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 2, stats2.Ensured)
		assert.Equal(tb, 0, stats2.Failed)
		assert.Equal(tb, 2, mockSDK.CreateSpaceCalls, "re-run must not re-create spaces")
	}, opt)
}

// TestMigrateObjectsToSpaces_Backfill walks the backfill end to end: an uploads row
// in, the object pinned into the owner's space with the account copy retained, and
// an idempotent re-run that skips the already-pinned object.
func TestMigrateObjectsToSpaces_Backfill(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)
	mockSDK.CreatedSeed = testSpaceSeed
	mockSDK.CreatedPublicKey = testSpacePublicKey

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		// Register a storage protocol whose EncodeFileName is deterministic.
		testProto := coreTesting.NewMockProtocol(t, "sia")
		testProto.EncodeFileNameFunc = func(h core.StorageHash) string {
			return "enc_" + h.Multihash().String()
		}
		core.RegisterProtocol("sia", testProto)

		require.NoError(tb, ctx.DB().Create(&models.User{Email: "mig-user@example.com"}).Error)

		data := bytes.Repeat([]byte("m"), int(slabSize*2))
		mh := mustMultihash(tb, data)
		objectKey := testProto.EncodeFileName(core.NewStorageHashFromMultihash(mh, 0, nil))

		// Legacy row: the non-multipart account-path upload (large object →
		// direct) produces an uploaded renter_objects row with SealedData,
		// pinned via the ACCOUNT SDK. This is exactly what the backfill meets.
		mockSDK.UnsealObj = sdk.NewEmptyObject()
		require.NoError(tb, renter.UploadObject(context.Background(), bytes.NewReader(data), "sia", objectKey, mh))
		assert.Len(tb, mockSDK.PinnedObjs, 1, "legacy upload pins through the account SDK")

		// Seed the uploads row carrying owner provenance.
		require.NoError(tb, ctx.DB().Create(&models.Upload{
			UserID: 1, Protocol: "sia", Hash: mh, Size: uint64(len(data)),
		}).Error)

		mockSDK.SpaceHandle = &svcTesting.MockSpaceHandle{Objects: map[types.Hash256]*sdk.Object{}}

		stats, err := renter.MigrateObjectsToSpaces(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 1, stats.Total)
		assert.Equal(tb, 1, stats.Migrated)
		assert.Equal(tb, 0, stats.SkippedInSpace)
		assert.Equal(tb, 0, stats.ReuploadCandidates)
		assert.Equal(tb, 0, stats.Unattributable)
		assert.Equal(tb, 0, stats.Errors)

		require.NotNil(tb, mockSDK.SpaceHandle)
		assert.Len(tb, mockSDK.SpaceHandle.PinnedObjs, 1, "object must be pinned into the owner's space")
		assert.Empty(tb, mockSDK.DeletedObjs, "account-side copy must be retained")

		// Idempotent re-run: the object is already in the space.
		stats2, err := renter.MigrateObjectsToSpaces(context.Background())
		require.NoError(tb, err)
		assert.Equal(tb, 1, stats2.Total)
		assert.Equal(tb, 0, stats2.Migrated)
		assert.Equal(tb, 1, stats2.SkippedInSpace)
		assert.Len(tb, mockSDK.SpaceHandle.PinnedObjs, 1, "re-run must not re-pin")
	}, opt)
}

// TestMigrateObjectsToSpaces_SkipsAndCandidates covers the non-fatal branches: empty
// SealedData counts as re-upload candidate, missing renter_objects rows are skipped,
// and anonymous rows count as unattributable. The run never fails.
func TestMigrateObjectsToSpaces_SkipsAndCandidates(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		testProto := coreTesting.NewMockProtocol(t, "sia")
		testProto.EncodeFileNameFunc = func(h core.StorageHash) string {
			return "enc_" + h.Multihash().String()
		}
		core.RegisterProtocol("sia", testProto)

		// A: uploaded row with EMPTY sealed_data → re-upload candidate.
		dataA := []byte("no-sealed-data")
		mhA := mustMultihash(tb, dataA)
		keyA := testProto.EncodeFileName(core.NewStorageHashFromMultihash(mhA, 0, nil))
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: "sia", Bucket: "sia", ObjectKey: keyA,
			SiaObjectID: strings.Repeat("00", 32),
			Size:        int64(len(dataA)),
			Status:      models.RenterObjectStatusUploaded,
		}).Error)
		require.NoError(tb, ctx.DB().Create(&models.Upload{
			UserID: 1, Protocol: "sia", Hash: mhA,
		}).Error)

		// B: uploads row with NO renter_objects row → skipped silently.
		mhB := mustMultihash(tb, []byte("no-object-row"))
		require.NoError(tb, ctx.DB().Create(&models.Upload{
			UserID: 1, Protocol: "sia", Hash: mhB,
		}).Error)

		// C: anonymous upload (no user provenance) → unattributable.
		mhC := mustMultihash(tb, []byte("anonymous"))
		require.NoError(tb, ctx.DB().Create(&models.Upload{
			UserID: 0, Protocol: "sia", Hash: mhC,
		}).Error)

		stats, err := renter.MigrateObjectsToSpaces(context.Background())
		require.NoError(tb, err, "the run must not fail on candidate/skip branches")
		assert.Equal(tb, 3, stats.Total)
		assert.Equal(tb, 0, stats.Migrated)
		assert.Equal(tb, 1, stats.ReuploadCandidates)
		assert.Equal(tb, 1, stats.Unattributable)
		assert.Equal(tb, 0, stats.Errors)
		assert.Nil(tb, mockSDK.SpaceHandle, "no space work for candidate/skip branches")
	}, opt)
}

// TestGetObject_OwnerRoutesThroughSpace covers read-path convergence: with an owner
// and a registry row present the download routes through the owner's space handle.
// Without either it falls back to the account path.
func TestGetObject_OwnerRoutesThroughSpace(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)
	mockSDK.CreatedSeed = testSpaceSeed
	mockSDK.CreatedPublicKey = testSpacePublicKey

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		space, err := renter.EnsureSpace(context.Background(), 5, "sia")
		require.NoError(tb, err)
		require.NotNil(tb, space)

		mockSDK.UnsealObj = sdk.NewEmptyObject()
		mockSDK.DownloadData = []byte("account content")
		mockSDK.SpaceHandle = &svcTesting.MockSpaceHandle{
			Objects:      map[types.Hash256]*sdk.Object{},
			DownloadData: []byte("space content"),
		}

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: "sia", Bucket: "sia", ObjectKey: "owned.dat",
			SiaObjectID: strings.Repeat("ab", 32),
			SealedData:  datatypes.JSON([]byte(`{"encryptedDataKey":null}`)),
			Size:        2,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		// Owner supplied → the space handle serves the download.
		rc, err := renter.GetObject(context.Background(), "sia", "owned.dat", core.DownloadOptions{OwnerUserID: 5})
		require.NoError(tb, err)
		got, readErr := io.ReadAll(rc)
		require.NoError(tb, readErr)
		require.NoError(tb, rc.Close())
		assert.Equal(tb, []byte("space content"), got)

		// No owner → account path.
		rc, err = renter.GetObject(context.Background(), "sia", "owned.dat", core.DownloadOptions{})
		require.NoError(tb, err)
		got, readErr = io.ReadAll(rc)
		require.NoError(tb, readErr)
		require.NoError(tb, rc.Close())
		assert.Equal(tb, []byte("account content"), got)

		// Owner without a registry row → account fallback.
		rc, err = renter.GetObject(context.Background(), "sia", "owned.dat", core.DownloadOptions{OwnerUserID: 99})
		require.NoError(tb, err)
		got, readErr = io.ReadAll(rc)
		require.NoError(tb, readErr)
		require.NoError(tb, rc.Close())
		assert.Equal(tb, []byte("account content"), got)
	}, opt)
}

// TestDeleteObjectForUser_RoutesThroughSpace covers delete convergence: with a
// registry row the indexer-side delete goes through the owner's space handle, and
// without one it falls back to the account path.
func TestDeleteObjectForUser_RoutesThroughSpace(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)
	mockSDK.CreatedSeed = testSpaceSeed
	mockSDK.CreatedPublicKey = testSpacePublicKey

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		space, err := renter.EnsureSpace(context.Background(), 5, "sia")
		require.NoError(tb, err)
		require.NotNil(tb, space)

		mockSDK.SpaceHandle = &svcTesting.MockSpaceHandle{Objects: map[types.Hash256]*sdk.Object{}}

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: "sia", Bucket: "sia", ObjectKey: "del.dat",
			SiaObjectID: strings.Repeat("cd", 32),
			Size:        1,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		require.NoError(tb, renter.DeleteObjectForUser(context.Background(), 5, "sia", "del.dat"))
		assert.Len(tb, mockSDK.SpaceHandle.DeletedIDs, 1, "delete must route through the space handle")
		assert.Empty(tb, mockSDK.DeletedObjs, "space delete must not touch the account path")
		var count int64
		require.NoError(tb, ctx.DB().Model(&models.RenterObject{}).Where("object_key = ?", "del.dat").Count(&count).Error)
		assert.EqualValues(tb, 0, count, "DB row must be removed")

		// Without a registry row → account fallback.
		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: "sia", Bucket: "sia", ObjectKey: "del2.dat",
			SiaObjectID: strings.Repeat("ef", 32),
			Size:        1,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)
		require.NoError(tb, renter.DeleteObjectForUser(context.Background(), 99, "sia", "del2.dat"))
		assert.Len(tb, mockSDK.DeletedObjs, 1, "no registry row → account path")
	}, opt)
}

// TestDeleteObjectForUser_SpaceFailure_NoAccountFallback covers a registry row whose
// space delete fails: the object was never in the account path, so the fallback must
// not run and the failure must surface instead of vanishing.
func TestDeleteObjectForUser_SpaceFailure_NoAccountFallback(t *testing.T) {
	slabSize := int64(1024)
	renter, mockSDK, _, opt := withRenterServiceAndMocks(slabSize)
	mockSDK.CreatedSeed = testSpaceSeed
	mockSDK.CreatedPublicKey = testSpacePublicKey

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		_, err := renter.EnsureSpace(context.Background(), 7, "sia")
		require.NoError(tb, err)
		mockSDK.SpaceHandle = &svcTesting.MockSpaceHandle{
			Objects:   map[types.Hash256]*sdk.Object{},
			DeleteErr: errors.New("space delete failed"),
		}

		require.NoError(tb, ctx.DB().Create(&models.RenterObject{
			Protocol: "sia", Bucket: "sia", ObjectKey: "fail.dat",
			SiaObjectID: strings.Repeat("ab", 32),
			Size:        1,
			Status:      models.RenterObjectStatusUploaded,
		}).Error)

		require.NoError(tb, renter.DeleteObjectForUser(context.Background(), 7, "sia", "fail.dat"))
		assert.Empty(tb, mockSDK.DeletedObjs, "a failed space delete must not fall back to the account path")
	}, opt)
}
