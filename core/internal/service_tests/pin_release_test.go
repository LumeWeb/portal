package service_tests

import (
	"context"
	"sync"
	"testing"

	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	coreMocks "go.lumeweb.com/portal/core/testing/mocks"
	dbMocks "go.lumeweb.com/portal/db/mocks"
	"go.lumeweb.com/portal/db/models"
	pevent "go.lumeweb.com/portal/event"
	"go.lumeweb.com/portal/service"
	"gorm.io/gorm"
)

// Release coordination: reference-aware reclaim on PinService.
// Unpinning deletes only the pin row; ReleaseUpload reclaims the upload record
// and its artifact exactly when the last pin goes.

// releaseFixture wires a real PinService + UploadService and a spy RenterService
// that records DeleteObject calls. It returns the renter spy's encoded file-name
// function and the test-context options.
func releaseFixture(t *testing.T, protocol string) (func(core.StorageHash) string, []coreTesting.TestContextBuilderOption) {
	t.Helper()

	testProto := coreTesting.NewMockProtocol(t, protocol)
	encodedName := func(h core.StorageHash) string {
		return "enc_" + h.Multihash().String()
	}
	testProto.EncodeFileNameFunc = encodedName

	renterSpy := newRenterSpy(t)
	opts := []coreTesting.TestContextBuilderOption{
		coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService),
		coreTesting.WithServiceFactory(core.PIN_SERVICE, service.NewPinService),
		coreTesting.WithMockService(core.RENTER_SERVICE, func(tb coreTesting.TB, _ coreTesting.TestContext) any {
			return renterSpy
		}),
		// Register the protocol during boot: the global registry is reset per
		// test case, so registration must happen inside the test lifecycle.
		coreTesting.WrapCoreOption(core.ContextWithStartupFunc(func(core.Context) error {
			core.RegisterProtocol(protocol, testProto)
			return nil
		})),
	}

	return encodedName, opts
}

// newRenterSpy creates a testify mock RenterService that accepts artifact
// deletions and records every call. Reclaim routes through DeleteObjectForUser
// (upload provenance), so both forms are accepted.
func newRenterSpy(t *testing.T) *coreMocks.MockRenterService {
	spy := coreMocks.NewMockRenterService(t)
	spy.On("DeleteObject", mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	spy.On("DeleteObjectForUser", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	return spy
}

// seedReleaseUpload creates an upload with a valid multihash and the given pins.
func seedReleaseUpload(tb coreTesting.TB, ctx coreTesting.TestContext, protocol string, data []byte, userIDs ...uint) (*models.Upload, core.StorageHash) {
	tb.Helper()

	mh, err := multihash.Sum(data, multihash.SHA2_256, -1)
	require.NoError(tb, err)

	upload := &models.Upload{Protocol: protocol, Hash: mh, UserID: 1}
	require.NoError(tb, ctx.DB().Create(upload).Error)

	for _, userID := range userIDs {
		require.NoError(tb, ctx.DB().Create(&models.Pin{UserID: userID, UploadID: upload.ID}).Error)
	}

	return upload, &testStorageHash{hash: data, mh: mh}
}

// Core acceptance scenario: two users pin one upload; only the second unpin reclaims the
// upload row and fires exactly one artifact deletion through the renter spy.
func TestPinService_ReleaseUpload_TwoUsers_SecondUnpinReclaims(t *testing.T) {
	const protocol = "release_two_users"
	encodedName, opts := releaseFixture(t, protocol)
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)
		pinService.RegisterPinModel(protocol, dbMocks.NewMockPinDataModel(t))

		upload, hash := seedReleaseUpload(tb, ctx, protocol, []byte("shared-content-two-users"), 1, 2)

		// First unpin: one pin remains, so no reclaim.
		require.NoError(tb, pinService.DeletePinByHash(context.Background(), protocol, hash, 1))

		var survivor models.Pin
		require.NoError(tb, ctx.DB().First(&survivor, &models.Pin{UploadID: upload.ID}).Error)

		// Upload row and artifact must both be intact.
		_, err := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE).GetUpload(context.Background(), protocol, hash)
		require.NoError(tb, err, "upload row must survive the first unpin")
		assert.Empty(tb, renterCalls(ctx), "artifact deletion must not run while pins remain")

		// Second unpin: last pin goes, reclaim triggers.
		require.NoError(tb, pinService.DeletePinByHash(context.Background(), protocol, hash, 2))

		var gone models.Upload
		err = ctx.DB().First(&gone, upload.ID).Error
		assert.ErrorIs(tb, err, gorm.ErrRecordNotFound, "upload row must be reclaimed with the last pin")

		require.Len(tb, renterCalls(ctx), 1, "exactly one artifact deletion on reclaim")
		// Reclaim routes through DeleteObjectForUser (userID first); assert the
		// trailing arguments so both signatures are covered.
		call := renterCalls(ctx)[0]
		assert.Equal(tb, protocol, call.Arguments[len(call.Arguments)-2])
		assert.Equal(tb, encodedName(hash), call.Arguments[len(call.Arguments)-1])
	}, opts...)
}

// TestPinService_ReleaseUpload_NonZeroPins_NoOp verifies that releasing an
// upload that still has pins is a no-op success: nothing is deleted.
func TestPinService_ReleaseUpload_NonZeroPins_NoOp(t *testing.T) {
	const protocol = "release_nonzero_pins"
	_, opts := releaseFixture(t, protocol)
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)

		upload, _ := seedReleaseUpload(tb, ctx, protocol, []byte("still-referenced"), 1, 2, 3)

		require.NoError(tb, pinService.ReleaseUpload(context.Background(), upload.ID))

		var intact models.Upload
		require.NoError(tb, ctx.DB().First(&intact, upload.ID).Error, "upload must survive while pins remain")
		assert.Empty(tb, renterCalls(ctx), "artifact deletion must not run for a referenced upload")
	}, opts...)
}

// TestPinService_ReleaseUpload_ConcurrentDoubleRelease documents last-unpin semantics: two
// concurrent releases yield one effective reclaim and no errors. SQLite serializes writers,
// so the RowsAffected==0 guard is correct-by-trace (MySQL row locks), not exercised here.
func TestPinService_ReleaseUpload_ConcurrentDoubleRelease(t *testing.T) {
	const protocol = "release_concurrent"
	_, opts := releaseFixture(t, protocol)
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		recorder := coreTesting.NewEventRecorder()
		recorder.Listen(ctx, pevent.EVENT_UPLOAD_RECLAIMED)
		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)

		upload, _ := seedReleaseUpload(tb, ctx, protocol, []byte("race-content"), 1)

		// Remove the last pin row first so both releases race on reclaim itself.
		require.NoError(tb, ctx.DB().Unscoped().Delete(&models.Pin{}, upload.ID).Error)

		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				errs[idx] = pinService.ReleaseUpload(context.Background(), upload.ID)
			}(i)
		}
		wg.Wait()

		assert.NoError(tb, errs[0], "first release must succeed")
		assert.NoError(tb, errs[1], "losing release must be a no-op success, not an error blowup")

		var gone models.Upload
		assert.ErrorIs(tb, ctx.DB().First(&gone, upload.ID).Error, gorm.ErrRecordNotFound)
		assert.Len(tb, renterCalls(ctx), 1, "exactly one effective artifact deletion")
		assert.Len(tb, recorder.GetEvents(pevent.EVENT_UPLOAD_RECLAIMED), 1, "exactly one reclaim event")
	}, opts...)
}

// TestPinService_ReleaseUpload_FiresEvent verifies the single reclaim event is
// fired after a successful reclaim (and not on no-op releases), asserted via
// the repo's EventRecorder convention.
func TestPinService_ReleaseUpload_FiresEvent(t *testing.T) {
	const protocol = "release_event"
	_, opts := releaseFixture(t, protocol)
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		recorder := coreTesting.NewEventRecorder()
		recorder.Listen(ctx, pevent.EVENT_UPLOAD_RECLAIMED)
		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)

		upload, _ := seedReleaseUpload(tb, ctx, protocol, []byte("event-content"), 1)

		// No-op release (pin remains): no event.
		require.NoError(tb, pinService.ReleaseUpload(context.Background(), upload.ID))
		assert.False(tb, recorder.HasEvent(pevent.EVENT_UPLOAD_RECLAIMED), "no event while pins remain")

		// Last pin removed via the unpin flow: reclaim fires the event.
		require.NoError(tb, ctx.DB().Unscoped().Delete(&models.Pin{}, upload.ID).Error)
		require.NoError(tb, pinService.ReleaseUpload(context.Background(), upload.ID))

		events := recorder.GetEvents(pevent.EVENT_UPLOAD_RECLAIMED)
		require.Len(tb, events, 1)
	}, opts...)
}

// renterCalls extracts the recorded DeleteObject calls from the spy renter
// registered in the test context.
func renterCalls(ctx coreTesting.TestContext) []mock.Call {
	renter := core.GetService[core.RenterService](ctx, core.RENTER_SERVICE)
	spy, ok := renter.(*coreMocks.MockRenterService)
	if !ok {
		return nil
	}
	var calls []mock.Call
	for _, c := range spy.Calls {
		if c.Method == "DeleteObject" || c.Method == "DeleteObjectForUser" {
			calls = append(calls, c)
		}
	}
	return calls
}
