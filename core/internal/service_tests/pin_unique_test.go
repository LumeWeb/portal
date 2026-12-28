package service_tests

import (
	"context"
	"testing"

	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	dbMocks "go.lumeweb.com/portal/db/mocks"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Same user pinning one upload twice yields exactly one row: the second CreatePin returns
// the first pin, recovering via a re-query outside the failed tx (no driver error codes).
func TestPinService_CreatePin_DuplicateClaimIsIdempotent(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		svc := core.GetService[core.PinService](ctx, core.PIN_SERVICE)

		protocol := "pin_unique_dup"
		model := dbMocks.NewMockPinDataModel(t)
		svc.RegisterPinModel(protocol, model)
		testProto := coreTesting.NewMockProtocol(t, protocol)
		core.RegisterProtocol(protocol, testProto)

		upload := &models.Upload{
			Protocol: protocol,
			Hash:     []byte("hash_dup_claim"),
		}
		require.NoError(tb, ctx.DB().Create(upload).Error)

		first, err := svc.CreatePin(context.Background(), &models.Pin{UserID: 1, UploadID: upload.ID}, nil)
		require.NoError(tb, err)
		require.NotNil(tb, first)

		// Sequential duplicate claim (simulates the concurrent loser): must
		// return the existing pin instead of propagating the violation.
		second, err := svc.CreatePin(context.Background(), &models.Pin{UserID: 1, UploadID: upload.ID}, nil)
		require.NoError(tb, err, "duplicate claim by the same user must be idempotent")
		require.NotNil(tb, second)

		assert.Equal(tb, first.ID, second.ID, "second claim must return the first pin")
		assert.Equal(tb, uint(1), second.UserID)
		assert.Equal(tb, upload.ID, second.UploadID)
		require.NotNil(tb, second.Upload, "returned pin must carry the preloaded upload")

		var rowCount int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.Pin{}).
			Where("upload_id = ? AND user_id = ?", upload.ID, 1).Count(&rowCount).Error)
		assert.EqualValues(tb, 1, rowCount, "exactly one pin row must exist for the pair")
	}, coreTesting.WithServiceFactory(core.PIN_SERVICE, service.NewPinService))
}

// Hard-delete + unique-index interop: unpin removes the row outright so the same user can
// re-pin. A second user's pin is kept so the unpin does not trigger reference-aware reclaim
// (the upload row must survive for the re-pin to resolve).
func TestPinService_DeletePin_ThenRepinSucceeds(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		svc := core.GetService[core.PinService](ctx, core.PIN_SERVICE)

		protocol := "pin_unique_repin"
		model := dbMocks.NewMockPinDataModel(t)
		svc.RegisterPinModel(protocol, model)
		testProto := coreTesting.NewMockProtocol(t, protocol)
		core.RegisterProtocol(protocol, testProto)

		upload := &models.Upload{
			Protocol: protocol,
			Hash:     []byte("hash_repin"),
		}
		require.NoError(tb, ctx.DB().Create(upload).Error)

		pin, err := svc.CreatePin(context.Background(), &models.Pin{UserID: 1, UploadID: upload.ID}, nil)
		require.NoError(tb, err)
		require.NotNil(tb, pin)

		// Keep the upload referenced so unpinning does not reclaim it.
		require.NoError(tb, ctx.DB().Create(&models.Pin{UserID: 2, UploadID: upload.ID}).Error)

		require.NoError(tb, svc.DeletePin(context.Background(), pin.ID))

		// Hard delete: the row must be gone even ignoring soft-delete filters.
		var rowCount int64
		require.NoError(tb, ctx.DB().Unscoped().Model(&models.Pin{}).
			Where("upload_id = ? AND user_id = ?", upload.ID, 1).Count(&rowCount).Error)
		assert.Zero(tb, rowCount, "unpin must hard-delete the pin row")

		// Re-pin by the same user succeeds and creates exactly one fresh row.
		repinned, err := svc.CreatePin(context.Background(), &models.Pin{UserID: 1, UploadID: upload.ID}, nil)
		require.NoError(tb, err, "re-pin after unpin must succeed")
		require.NotNil(tb, repinned)
		assert.NotEqual(tb, pin.ID, repinned.ID, "re-pin creates a fresh pin row")

		require.NoError(tb, ctx.DB().Unscoped().Model(&models.Pin{}).
			Where("upload_id = ? AND user_id = ?", upload.ID, 1).Count(&rowCount).Error)
		assert.EqualValues(tb, 1, rowCount, "exactly one pin row after re-pin")
	}, coreTesting.WithServiceFactory(core.PIN_SERVICE, service.NewPinService))
}
