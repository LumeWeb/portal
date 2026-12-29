package service_tests

import (
	"context"
	"fmt"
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
)

// Unpin contract: unpinning is reference bookkeeping only. It hard-deletes the pin row
// and its protocol data but never deletes the shared upload row or its stored bytes,
// regardless of how many pins remain.

func releaseFixture(t *testing.T, protocol string) []coreTesting.TestContextBuilderOption {
	t.Helper()

	testProto := coreTesting.NewMockProtocol(t, protocol)
	renterSpy := newRenterSpy(t)
	return []coreTesting.TestContextBuilderOption{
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
}

// newRenterSpy creates a mock RenterService that records artifact-deletion calls.
// Expectations are Maybe() so zero calls is valid: unpinning must never reach it.
func newRenterSpy(t *testing.T) *coreMocks.MockRenterService {
	spy := coreMocks.NewMockRenterService(t)
	spy.On("DeleteObject", mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	spy.On("DeleteObjectForUser", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	return spy
}

func seedUnpinUpload(tb coreTesting.TB, ctx coreTesting.TestContext, protocol string, data []byte, userIDs ...uint) (*models.Upload, core.StorageHash) {
	tb.Helper()

	mh, err := multihash.Sum(data, multihash.SHA2_256, -1)
	require.NoError(tb, err)

	upload := &models.Upload{Protocol: protocol, Hash: mh, UserID: 1}
	require.NoError(tb, boundedDB(tb, ctx).Create(upload).Error)

	for _, userID := range userIDs {
		require.NoError(tb, boundedDB(tb, ctx).Create(&models.Pin{UserID: userID, UploadID: upload.ID}).Error)
	}

	return upload, &testStorageHash{hash: data, mh: mh}
}

func TestPinService_DeletePin_LastUnpin_KeepsUploadAndArtifact(t *testing.T) {
	const protocol = "unpin_last_keeps"
	opts := releaseFixture(t, protocol)
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		recorder := coreTesting.NewEventRecorder()
		recorder.Listen(ctx, pevent.EVENT_UPLOAD_RECLAIMED)

		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)
		pinService.RegisterPinModel(protocol, dbMocks.NewMockPinDataModel(t))

		upload, hash := seedUnpinUpload(tb, ctx, protocol, []byte("last-pin-content"), 1)

		require.NoError(tb, pinService.DeletePinByHash(context.Background(), protocol, hash, 1))

		var pinCount int64
		require.NoError(tb, boundedDB(tb, ctx).Unscoped().Model(&models.Pin{}).
			Where("upload_id = ?", upload.ID).Count(&pinCount).Error)
		assert.Zero(tb, pinCount, "unpin must hard-delete the pin row")

		var intact models.Upload
		require.NoError(tb, boundedDB(tb, ctx).First(&intact, upload.ID).Error,
			"upload row must survive the last unpin")
		_, err := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE).
			GetUpload(context.Background(), protocol, hash)
		require.NoError(tb, err, "upload must remain resolvable after the last unpin")

		assert.Empty(tb, renterCalls(tb, ctx), "unpinning must never invoke artifact deletion")
		assert.False(tb, recorder.HasEvent(pevent.EVENT_UPLOAD_RECLAIMED),
			"unpin path must not fire the reclaim event")
	}, opts...)
}

func TestPinService_Unpin_NeverReclaims_RegardlessOfPinCount(t *testing.T) {
	for _, pinCount := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("pins=%d", pinCount), func(t *testing.T) {
			protocol := fmt.Sprintf("unpin_never_reclaims_%d", pinCount)
			opts := releaseFixture(t, protocol)
			coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
				pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
				require.NotNil(tb, pinService)
				pinService.RegisterPinModel(protocol, dbMocks.NewMockPinDataModel(t))

				userIDs := make([]uint, pinCount)
				for i := range userIDs {
					userIDs[i] = uint(i + 1)
				}
				upload, hash := seedUnpinUpload(tb, ctx, protocol, []byte("shared-content"), userIDs...)

				for _, userID := range userIDs {
					require.NoError(tb, pinService.DeletePinByHash(context.Background(), protocol, hash, userID))

					var intact models.Upload
					require.NoError(tb, boundedDB(tb, ctx).First(&intact, upload.ID).Error,
						"upload row must survive every unpin")
					assert.Empty(tb, renterCalls(tb, ctx), "artifact deletion must never run from the unpin path")
				}

				var remaining int64
				require.NoError(tb, boundedDB(tb, ctx).Unscoped().Model(&models.Pin{}).
					Where("upload_id = ?", upload.ID).Count(&remaining).Error)
				assert.Zero(tb, remaining, "every pin row must be gone after unpinning all users")
			}, opts...)
		})
	}
}

// renterCalls extracts the recorded DeleteObject calls from the spy renter
// registered in the test context. A wiring mismatch is fatal: without the
// spy, every "no deletion" assertion would pass vacuously.
func renterCalls(tb coreTesting.TB, ctx coreTesting.TestContext) []mock.Call {
	renter := core.GetService[core.RenterService](ctx, core.RENTER_SERVICE)
	spy, ok := renter.(*coreMocks.MockRenterService)
	require.True(tb, ok, "RENTER_SERVICE must be the spy mock")
	var calls []mock.Call
	for _, c := range spy.Calls {
		if c.Method == "DeleteObject" || c.Method == "DeleteObjectForUser" {
			calls = append(calls, c)
		}
	}
	return calls
}

// TestPinService_DeletePin_PassesThroughToProtocolPinHandler documents the settled
// decision: the DeleteProtocolPin call stays wired as a deliberate no-op pass-through
// (plugins clean up their own records; no core→plugin callback indirection), and must
// still run exactly once with the deleted pin's ID while the unpin contract holds.
func TestPinService_DeletePin_PassesThroughToProtocolPinHandler(t *testing.T) {
	const protocol = "unpin_hook_passthrough"

	var deletedIDs []uint
	testProto := coreTesting.NewMockProtocol(t, protocol)
	testProto.PinHandlerValue = coreTesting.NewMockProtocolPinHandler(t).
		WithCreateProtocolPin(func(context.Context, uint, any) error { return nil }).
		WithDeleteProtocolPin(func(_ context.Context, id uint) error {
			deletedIDs = append(deletedIDs, id)
			return nil
		})

	opts := []coreTesting.TestContextBuilderOption{
		coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService),
		coreTesting.WithServiceFactory(core.PIN_SERVICE, service.NewPinService),
		// Register the protocol during boot: the global registry is reset per
		// test case, so registration must happen inside the test lifecycle.
		coreTesting.WrapCoreOption(core.ContextWithStartupFunc(func(core.Context) error {
			core.RegisterProtocol(protocol, testProto)
			return nil
		})),
	}

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)

		upload, hash := seedUnpinUpload(tb, ctx, protocol, []byte("hook-passthrough-content"), 1)

		var pin models.Pin
		require.NoError(tb, boundedDB(tb, ctx).First(&pin, &models.Pin{UploadID: upload.ID, UserID: 1}).Error)

		require.NoError(tb, pinService.DeletePin(context.Background(), pin.ID))

		assert.Equal(tb, []uint{pin.ID}, deletedIDs,
			"DeleteProtocolPin must be invoked exactly once with the deleted pin's ID")

		var remaining int64
		require.NoError(tb, boundedDB(tb, ctx).Unscoped().Model(&models.Pin{}).
			Where("upload_id = ?", upload.ID).Count(&remaining).Error)
		assert.Zero(tb, remaining, "the pin row must still be hard-deleted")

		_, err := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE).
			GetUpload(context.Background(), protocol, hash)
		require.NoError(tb, err, "upload row must survive the unpin")
	}, opts...)
}
