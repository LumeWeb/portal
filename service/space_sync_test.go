package service_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"

	coreTesting "go.lumeweb.com/portal/core/testing"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/service/internal/indexd"
	svcTesting "go.lumeweb.com/portal/service/testing"
	"gorm.io/datatypes"
)

// Space event sync tests cover the per-space sealed-data refresh loop: each renter_spaces row
// tracks its own event cursor and SyncSpaceSealedData refreshes renter_objects.sealed_data from
// those feeds. Mocks are hand-adapted because mockery is broken under go 1.27.

// syncTestSeed / syncTestSeedB are deterministic space seeds; distinct seeds
// give the two-space isolation test independent handles.
var (
	syncTestSeed = func() (s [32]byte) {
		s[0] = 0x11
		s[31] = 0x22
		return
	}()
	syncTestSeedB = func() (s [32]byte) {
		s[0] = 0x33
		s[31] = 0x44
		return
	}()
	syncTestPublicKey = func() (p [32]byte) {
		for i := range p {
			p[i] = byte(0x80 + i)
		}
		return
	}()
)

// syncFixtureBase anchors fixture event timestamps deterministically.
var syncFixtureBase = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

// syncFixtureEvent builds a write event n hours after the fixture base. Mock objects carry zero
// IDs, so events are told apart by timestamp — the cursor pair is (UpdatedAt, ID), derived the same
// way as the fork's ObjectEvent.Cursor().
func syncFixtureEvent(n int) sdk.ObjectEvent {
	return sdk.ObjectEvent{
		ID:        types.Hash256{},
		Deleted:   false,
		UpdatedAt: syncFixtureBase.Add(time.Duration(n) * time.Hour),
		Object:    sdk.NewEmptyObject(),
	}
}

// insertSpaceRow persists a renter_spaces registry row with the given seed.
func insertSpaceRow(tb coreTesting.TB, ctx coreTesting.TestContext, userID uint, protocol string, seed [32]byte) models.RenterSpace {
	row := models.RenterSpace{
		UserID:         userID,
		Protocol:       protocol,
		SpacePublicKey: hex.EncodeToString(syncTestPublicKey[:]),
		SpaceKeySeed:   hex.EncodeToString(seed[:]),
	}
	require.NoError(tb, ctx.DB().Create(&row).Error)
	return row
}

// assertCursorEquals compares a persisted JSON cursor against an expected
// sdk.EventCursor (timestamps with Equal, IDs with ==).
func assertCursorEquals(tb coreTesting.TB, stored string, want sdk.EventCursor) {
	require.NotEmpty(tb, stored)
	var got sdk.EventCursor
	require.NoError(tb, json.Unmarshal([]byte(stored), &got))
	assert.True(tb, got.After.Equal(want.After), "cursor timestamp: got %v want %v", got.After, want.After)
	assert.Equal(tb, want.AfterID, got.AfterID)
}

// TestSyncSpaceSealedData_CursorResume proves the persisted per-space cursor makes passes
// incremental: the first pass starts from a zero cursor and persists the last event position, and a
// later pass resumes after it and sees only events appended since.
func TestSyncSpaceSealedData_CursorResume(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		handle := &svcTesting.MockSpaceHandle{
			EventsFixture: []sdk.ObjectEvent{syncFixtureEvent(1), syncFixtureEvent(2), syncFixtureEvent(3)},
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{syncTestSeed: handle}

		row := insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)
		require.Empty(tb, row.SyncCursor, "fresh registry rows start with no cursor")

		// First pass: zero cursor (feed start), all three events consumed, then
		// one empty tail page ends the pass.
		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))
		assert.True(tb, handle.EventsFirstCursor.IsZero(), "first pass must fetch from the feed start")
		assert.Equal(tb, 2, handle.EventsCalls, "full page plus one empty tail page")
		assert.Equal(tb, 3, mockSDK.SealCalls, "all three fixture events must be re-sealed")

		var stored models.RenterSpace
		require.NoError(tb, ctx.DB().First(&stored).Error)
		assertCursorEquals(tb, stored.SyncCursor, syncFixtureEvent(3).Cursor())

		// Second pass with nothing new: resumes after the persisted position,
		// empty page, cursor unmoved.
		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))
		want := syncFixtureEvent(3).Cursor()
		assert.True(tb, handle.EventsCursor.After.Equal(want.After) && handle.EventsCursor.AfterID == want.AfterID,
			"second pass must resume from the persisted cursor, got %+v", handle.EventsCursor)
		assert.Equal(tb, 3, mockSDK.SealCalls, "no new events means no re-seals")

		// A fourth event appended since: the next pass sees only it.
		handle.EventsFixture = append(handle.EventsFixture, syncFixtureEvent(4))
		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))
		assert.Equal(tb, 4, mockSDK.SealCalls, "only the appended event may be re-sealed")

		var after models.RenterSpace
		require.NoError(tb, ctx.DB().First(&after).Error)
		assertCursorEquals(tb, after.SyncCursor, syncFixtureEvent(4).Cursor())
	}, opt)
}

// TestSyncSpaceSealedData_PerSpaceIsolation proves two spaces keep independent
// positions: each registry row's cursor tracks its own space's feed, and one
// space's events never surface in the other's handle.
func TestSyncSpaceSealedData_PerSpaceIsolation(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		handleA := &svcTesting.MockSpaceHandle{
			EventsFixture: []sdk.ObjectEvent{syncFixtureEvent(1), syncFixtureEvent(2)},
		}
		handleB := &svcTesting.MockSpaceHandle{
			EventsFixture: []sdk.ObjectEvent{syncFixtureEvent(5)},
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{
			syncTestSeed:  handleA,
			syncTestSeedB: handleB,
		}

		rowA := insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)
		rowB := insertSpaceRow(tb, ctx, 43, "ipfs", syncTestSeedB)

		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))
		assert.Equal(tb, 3, mockSDK.SealCalls, "both spaces' events must be processed")

		var a, b models.RenterSpace
		require.NoError(tb, ctx.DB().Where("id = ?", rowA.ID).First(&a).Error)
		require.NoError(tb, ctx.DB().Where("id = ?", rowB.ID).First(&b).Error)

		assertCursorEquals(tb, a.SyncCursor, syncFixtureEvent(2).Cursor())
		assertCursorEquals(tb, b.SyncCursor, syncFixtureEvent(5).Cursor())
		assert.NotEqual(tb, a.SyncCursor, b.SyncCursor, "spaces must keep independent positions")
	}, opt)
}

// TestSyncSpaceSealedData_SkipsDeletedEvents proves deletion-event parity with
// the account loop: deleted events are skipped (no re-seal, no row update),
// while the cursor still advances past them.
func TestSyncSpaceSealedData_SkipsDeletedEvents(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		deleted := syncFixtureEvent(1)
		deleted.Deleted = true // deletion event: object payload ignored, must be skipped
		handle := &svcTesting.MockSpaceHandle{EventsFixture: []sdk.ObjectEvent{deleted}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{syncTestSeed: handle}

		insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)

		// A row keyed on the deleted object's ID must stay untouched.
		objID := deleted.Object.ID().String()
		row := models.RenterObject{
			Protocol:    "sia",
			Bucket:      "sia",
			ObjectKey:   "deleted.dat",
			SiaObjectID: objID,
			SealedData:  datatypes.JSON(`{"marker":"old"}`),
			Size:        10,
			Status:      models.RenterObjectStatusUploaded,
		}
		require.NoError(tb, ctx.DB().Create(&row).Error)

		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))
		assert.Equal(tb, 0, mockSDK.SealCalls, "deleted events must not be re-sealed")

		var stored models.RenterObject
		require.NoError(tb, ctx.DB().First(&stored).Error)
		assert.JSONEq(tb, `{"marker":"old"}`, string(stored.SealedData), "deleted object's sealed_data must not be touched")

		// The cursor still advances past the deletion so the feed is not rescanned.
		var space models.RenterSpace
		require.NoError(tb, ctx.DB().First(&space).Error)
		assertCursorEquals(tb, space.SyncCursor, deleted.Cursor())
	}, opt)
}

// TestSyncSpaceSealedData_RefreshesSealedDataBySiaObjectID proves the row update predicate.
// Only "uploaded" rows matching sia_object_id are refreshed, leaving other statuses and IDs alone.
func TestSyncSpaceSealedData_RefreshesSealedDataBySiaObjectID(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		ev := syncFixtureEvent(1)
		handle := &svcTesting.MockSpaceHandle{EventsFixture: []sdk.ObjectEvent{ev}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{syncTestSeed: handle}
		insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)

		objID := ev.Object.ID().String()
		wantSealed, err := json.Marshal(mockSDK.SealObj)
		require.NoError(tb, err)

		uploading := models.RenterObject{
			Protocol:    "sia",
			Bucket:      "sia",
			ObjectKey:   "fresh.dat",
			SiaObjectID: objID,
			SealedData:  datatypes.JSON(`{"marker":"old"}`),
			Size:        10,
			Status:      models.RenterObjectStatusUploaded,
		}
		packing := models.RenterObject{
			Protocol:    "sia",
			Bucket:      "sia",
			ObjectKey:   "still-packing.dat",
			SiaObjectID: objID, // same ID, wrong status: must not be touched
			SealedData:  datatypes.JSON(`{"marker":"packing"}`),
			Size:        10,
			Status:      models.RenterObjectStatusPacking,
		}
		decoy := models.RenterObject{
			Protocol:    "sia",
			Bucket:      "sia",
			ObjectKey:   "other.dat",
			SiaObjectID: "ff" + objID[2:], // different ID: must not be touched
			SealedData:  datatypes.JSON(`{"marker":"decoy"}`),
			Size:        10,
			Status:      models.RenterObjectStatusUploaded,
		}
		for _, r := range []models.RenterObject{uploading, packing, decoy} {
			require.NoError(tb, ctx.DB().Create(&r).Error)
		}

		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))
		assert.Equal(tb, 1, mockSDK.SealCalls)

		var fresh models.RenterObject
		require.NoError(tb, ctx.DB().Where("object_key = ?", "fresh.dat").First(&fresh).Error)
		assert.JSONEq(tb, string(wantSealed), string(fresh.SealedData), "uploaded row must be refreshed")

		var stillPacking models.RenterObject
		require.NoError(tb, ctx.DB().Where("object_key = ?", "still-packing.dat").First(&stillPacking).Error)
		assert.JSONEq(tb, `{"marker":"packing"}`, string(stillPacking.SealedData), "non-uploaded rows must not be touched")

		var other models.RenterObject
		require.NoError(tb, ctx.DB().Where("object_key = ?", "other.dat").First(&other).Error)
		assert.JSONEq(tb, `{"marker":"decoy"}`, string(other.SealedData), "unrelated rows must not be touched")
	}, opt)
}

// TestSyncSpaceSealedData_LoopSurvivesSpaceFailure proves one space's feed
// error is logged and skipped: the pass completes, the healthy space still
// syncs, and the failing space keeps its old cursor position.
func TestSyncSpaceSealedData_LoopSurvivesSpaceFailure(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		broken := &svcTesting.MockSpaceHandle{EventsErr: assert.AnError}
		healthy := &svcTesting.MockSpaceHandle{EventsFixture: []sdk.ObjectEvent{syncFixtureEvent(1)}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{
			syncTestSeed:  broken,
			syncTestSeedB: healthy,
		}

		badRow := insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)
		goodRow := insertSpaceRow(tb, ctx, 43, "ipfs", syncTestSeedB)

		// The pass must not fail because of one bad space.
		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))

		var bad, good models.RenterSpace
		require.NoError(tb, ctx.DB().Where("id = ?", badRow.ID).First(&bad).Error)
		require.NoError(tb, ctx.DB().Where("id = ?", goodRow.ID).First(&good).Error)
		assert.Empty(tb, bad.SyncCursor, "failing space must keep its position (retry from scratch next pass)")
		assertCursorEquals(tb, good.SyncCursor, syncFixtureEvent(1).Cursor())
		assert.Equal(tb, 1, mockSDK.SealCalls, "only the healthy space's event is re-sealed")
	}, opt)
}

// TestSyncSpaceSealedData_HoldsCursorBeforeFailedEvent proves a failed re-seal holds the cursor
// before that event, so the next pass retries it instead of leaving sealed_data stale forever.
func TestSyncSpaceSealedData_HoldsCursorBeforeFailedEvent(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		handle := &svcTesting.MockSpaceHandle{EventsFixture: []sdk.ObjectEvent{
			syncFixtureEvent(1), syncFixtureEvent(2), syncFixtureEvent(3),
		}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{syncTestSeed: handle}
		row := insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)

		mockSDK.SealFailOnCalls = []int{2}
		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))

		var held models.RenterSpace
		require.NoError(tb, ctx.DB().Where("id = ?", row.ID).First(&held).Error)
		assertCursorEquals(tb, held.SyncCursor, syncFixtureEvent(1).Cursor())
		assert.Equal(tb, 2, mockSDK.SealCalls, "the page must stop at the failing event")

		mockSDK.SealFailOnCalls = nil
		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))

		var resumed models.RenterSpace
		require.NoError(tb, ctx.DB().Where("id = ?", row.ID).First(&resumed).Error)
		assertCursorEquals(tb, resumed.SyncCursor, syncFixtureEvent(3).Cursor())
	}, opt)
}

// TestSyncSpaceSealedData_ClearsUnparseableCursor proves a cursor that cannot be decoded is dropped
// instead of failing every later pass: the same pass reads from feed start and persists a live position.
func TestSyncSpaceSealedData_ClearsUnparseableCursor(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		handle := &svcTesting.MockSpaceHandle{EventsFixture: []sdk.ObjectEvent{
			syncFixtureEvent(1), syncFixtureEvent(2),
		}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{syncTestSeed: handle}
		row := insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Where("id = ?", row.ID).
			Update("sync_cursor", "not-json").Error)

		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))
		assert.True(tb, handle.EventsFirstCursor.IsZero(), "an undecodable cursor must fall back to feed start")
		assert.Equal(tb, 2, mockSDK.SealCalls, "the whole feed may be replayed once")

		var stored models.RenterSpace
		require.NoError(tb, ctx.DB().Where("id = ?", row.ID).First(&stored).Error)
		assertCursorEquals(tb, stored.SyncCursor, syncFixtureEvent(2).Cursor())
	}, opt)
}

// TestSyncSpaceSealedData_ReplaysFeedAfterRejectedCursor proves a well-formed cursor the feed no longer
// recognises is recovered in-pass: the retry reads from the start and persists a live position over it.
func TestSyncSpaceSealedData_ReplaysFeedAfterRejectedCursor(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		handle := &svcTesting.MockSpaceHandle{EventsFixture: []sdk.ObjectEvent{
			syncFixtureEvent(1), syncFixtureEvent(2),
		}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{syncTestSeed: handle}
		row := insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)

		stale, err := json.Marshal(sdk.EventCursor{
			After:   syncFixtureBase.Add(72 * time.Hour),
			AfterID: types.Hash256{0xaa},
		})
		require.NoError(tb, err)
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Where("id = ?", row.ID).
			Update("sync_cursor", string(stale)).Error)

		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))
		assert.Equal(tb, 3, handle.EventsCalls, "one rejected fetch plus a full page and an empty tail")
		assert.True(tb, handle.EventsFirstCursor.After.Equal(syncFixtureBase.Add(72*time.Hour)),
			"the first attempt must use the persisted cursor, got %+v", handle.EventsFirstCursor)
		assert.Equal(tb, 2, mockSDK.SealCalls, "replay may re-seal both feed events")

		var stored models.RenterSpace
		require.NoError(tb, ctx.DB().Where("id = ?", row.ID).First(&stored).Error)
		assertCursorEquals(tb, stored.SyncCursor, syncFixtureEvent(2).Cursor())
	}, opt)
}

// TestSyncSpaceSealedData_KeepsPersistedPagesOnTransientFailure proves a fetch failure after a page has
// been persisted propagates without discarding that position, so the next pass resumes rather than rescans.
func TestSyncSpaceSealedData_KeepsPersistedPagesOnTransientFailure(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		// Pages are sized by indexd.syncBatchSize (100), so this feed splits into two fetches.
		const pageSize = 100
		fixture := make([]sdk.ObjectEvent, pageSize+50)
		for i := range fixture {
			fixture[i] = syncFixtureEvent(i + 1)
		}
		handle := &svcTesting.MockSpaceHandle{
			EventsFixture:   fixture,
			EventsErr:       errors.New("connection reset"),
			EventsErrOnCall: 2,
		}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{syncTestSeed: handle}
		row := insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)

		// The loop logs per-space failures and continues, so the pass returns nil.
		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))
		assert.Equal(tb, 2, handle.EventsCalls, "the failing page must not be retried from the start")

		var stored models.RenterSpace
		require.NoError(tb, ctx.DB().Where("id = ?", row.ID).First(&stored).Error)
		assertCursorEquals(tb, stored.SyncCursor, fixture[pageSize-1].Cursor())
	}, opt)
}

// TestSyncSpaceSealedData_DropsCursorWhenFeedUnavailable proves the row is cleared even when recovery
// cannot complete: keeping a position would fail every later pass once the feed returns.
func TestSyncSpaceSealedData_DropsCursorWhenFeedUnavailable(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		handle := &svcTesting.MockSpaceHandle{EventsErr: errors.New("feed unavailable")}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{syncTestSeed: handle}
		row := insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)
		require.NoError(tb, ctx.DB().Model(&models.RenterSpace{}).Where("id = ?", row.ID).
			Update("sync_cursor", "not-json").Error)

		require.NoError(tb, renter.SyncSpaceSealedData(context.Background()))

		var stored models.RenterSpace
		require.NoError(tb, ctx.DB().Where("id = ?", row.ID).First(&stored).Error)
		assert.Empty(tb, stored.SyncCursor, "the unusable cursor must be gone so a later pass can restart")
	}, opt)
}

// TestRenterService_Init_StartsSpaceSyncLoop_WhenSDKConfigured proves the Init
// wiring: with the SDK configured, booting the service starts the per-space
// loop, whose immediate first pass advances the registry cursor.
func TestRenterService_Init_StartsSpaceSyncLoop_WhenSDKConfigured(t *testing.T) {
	renter, mockSDK, _, opt := withRenterServiceAndMocks(1024)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		handle := &svcTesting.MockSpaceHandle{EventsFixture: []sdk.ObjectEvent{syncFixtureEvent(1)}}
		mockSDK.SpaceHandlesBySeed = map[[32]byte]indexd.SpaceHandle{syncTestSeed: handle}
		insertSpaceRow(tb, ctx, 42, "sia", syncTestSeed)

		// Init is idempotent (guards on the cancel funcs), so calling it after
		// boot wiring is safe whether or not boot already initialized.
		require.NoError(tb, renter.Init())
		t.Cleanup(func() { _ = renter.Stop() })

		// The loop's startup pass runs in a goroutine; wait for the cursor to land.
		var row models.RenterSpace
		deadline := time.Now().Add(5 * time.Second)
		for {
			require.NoError(tb, ctx.DB().First(&row).Error)
			if row.SyncCursor != "" {
				break
			}
			if time.Now().After(deadline) {
				tb.Fatalf("space sync loop did not advance the cursor within deadline")
			}
			time.Sleep(25 * time.Millisecond)
		}
		assertCursorEquals(tb, row.SyncCursor, syncFixtureEvent(1).Cursor())
	}, opt)
}
