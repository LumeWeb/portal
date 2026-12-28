package service_tests

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/multiformats/go-multihash"
	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/service"
	"gorm.io/gorm"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUploadService_SaveUpload(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		testHashBytes := []byte("test_hash")
		mh, err := multihash.Sum(testHashBytes, multihash.SHA2_256, -1)
		if err != nil {
			tb.Fatal(err)
		}

		// Create a test upload
		upload := &models.Upload{
			Hash:       mh,
			Protocol:   "test_protocol",
			UserID:     1,
			MimeType:   "test_mime",
			UploaderIP: "127.0.0.1",
			Size:       1024,
		}
		// Save the upload
		err = uploadService.SaveUpload(context.Background(), upload)
		require.NoError(tb, err)

		// Retrieve the upload and verify its values
		retrievedUpload, err := uploadService.GetUpload(context.Background(), "test_protocol", &testStorageHash{hash: testHashBytes, mh: mh})
		require.NoError(tb, err)
		assert.Equal(tb, upload.Hash, retrievedUpload.Hash)
		assert.Equal(tb, upload.Protocol, retrievedUpload.Protocol)
		assert.Equal(tb, upload.UserID, retrievedUpload.UserID)
		assert.Equal(tb, upload.MimeType, retrievedUpload.MimeType)
		assert.Equal(tb, upload.UploaderIP, retrievedUpload.UploaderIP)
		assert.Equal(tb, upload.Size, retrievedUpload.Size)

		// A second save under the same (hash, protocol) with different provenance
		// must not overwrite the write-once catalog fields.
		upload.UserID = 2
		upload.MimeType = "new_mime"
		upload.UploaderIP = "127.0.0.2"
		upload.Size = 2048

		err = uploadService.SaveUpload(context.Background(), upload)
		require.NoError(tb, err)

		// Retrieve the upload and verify provenance was not stolen
		updatedUpload, err := uploadService.GetUpload(context.Background(), "test_protocol", &testStorageHash{hash: testHashBytes, mh: mh})
		require.NoError(tb, err)
		assert.Equal(tb, uint(1), updatedUpload.UserID)
		assert.Equal(tb, "test_mime", updatedUpload.MimeType)
		assert.Equal(tb, "127.0.0.1", updatedUpload.UploaderIP)
		assert.Equal(tb, uint64(1024), updatedUpload.Size)

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

func TestUploadService_GetUpload(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		testHashBytes := []byte("test_hash")
		mh, err := multihash.Sum(testHashBytes, multihash.SHA2_256, -1)
		if err != nil {
			tb.Fatal(err)
		}

		// Create a test upload
		upload := &models.Upload{
			Hash:     mh,
			Protocol: "test_protocol",
		}
		err = uploadService.SaveUpload(context.Background(), upload)
		require.NoError(tb, err)

		// Retrieve the upload
		retrievedUpload, err := uploadService.GetUpload(context.Background(), "test_protocol", &testStorageHash{hash: testHashBytes, mh: mh})
		require.NoError(tb, err)
		assert.Equal(tb, upload.Hash, retrievedUpload.Hash)
		assert.Equal(tb, upload.Protocol, retrievedUpload.Protocol)

		// Test with non-existent upload
		_, err = uploadService.GetUpload(context.Background(), "test_protocol", &testStorageHash{mh: []byte("non_existent_hash")})
		assert.Error(tb, err)
		assert.True(tb, errors.Is(err, gorm.ErrRecordNotFound))

		// Test with nil hash
		_, err = uploadService.GetUpload(context.Background(), "test_protocol", &testStorageHash{hash: nil})
		assert.Error(tb, err)
		assert.True(tb, errors.Is(err, gorm.ErrRecordNotFound))

		// Test with empty hash
		_, err = uploadService.GetUpload(context.Background(), "test_protocol", &testStorageHash{hash: []byte{}})
		assert.Error(tb, err)
		assert.True(tb, errors.Is(err, gorm.ErrRecordNotFound))

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

func TestUploadService_DeleteUpload(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		testHashBytes := []byte("test_hash")
		mh, err := multihash.Sum(testHashBytes, multihash.SHA2_256, -1)
		require.NoError(tb, err)

		// Create a test upload with no pins
		upload := &models.Upload{
			Hash:     mh,
			Protocol: "test_protocol",
		}
		err = uploadService.SaveUpload(context.Background(), upload)
		require.NoError(tb, err)

		// Zero remaining pins -> delete succeeds
		err = uploadService.DeleteUpload(context.Background(), "test_protocol", &testStorageHash{hash: testHashBytes, mh: mh})
		require.NoError(tb, err)

		// Verify that the upload is deleted
		_, err = uploadService.GetUpload(context.Background(), "test_protocol", &testStorageHash{hash: testHashBytes, mh: mh})
		assert.Error(tb, err)
		assert.True(tb, errors.Is(err, gorm.ErrRecordNotFound))

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

func TestUploadService_GetAllUploads(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		// Create test uploads
		upload1 := &models.Upload{
			Hash:     []byte("test_hash1"),
			Protocol: "test_protocol1",
		}
		upload2 := &models.Upload{
			Hash:     []byte("test_hash2"),
			Protocol: "test_protocol2",
		}
		err := uploadService.SaveUpload(context.Background(), upload1)
		require.NoError(tb, err)
		err = uploadService.SaveUpload(context.Background(), upload2)
		require.NoError(tb, err)

		// Get all uploads
		uploads, err := uploadService.GetAllUploads(context.Background())
		require.NoError(tb, err)
		assert.Len(tb, uploads, 2)

		// Verify the uploads
		assert.Equal(tb, upload1.Hash, uploads[0].Hash)
		assert.Equal(tb, upload1.Protocol, uploads[0].Protocol)
		assert.Equal(tb, upload2.Hash, uploads[1].Hash)
		assert.Equal(tb, upload2.Protocol, uploads[1].Protocol)

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

func TestUploadService_GetUploadByID(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		// Create a test upload
		upload := &models.Upload{
			Hash:     []byte("test_hash"),
			Protocol: "test_protocol",
		}
		err := uploadService.SaveUpload(context.Background(), upload)
		require.NoError(tb, err)

		// Retrieve the upload by ID
		retrievedUpload, err := uploadService.GetUploadByID(context.Background(), upload.ID)
		require.NoError(tb, err)
		assert.Equal(tb, upload.Hash, retrievedUpload.Hash)
		assert.Equal(tb, upload.Protocol, retrievedUpload.Protocol)

		// Test with non-existent upload ID
		_, err = uploadService.GetUploadByID(context.Background(), 999)
		assert.Error(tb, err)
		assert.True(tb, errors.Is(err, gorm.ErrRecordNotFound))

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

func TestUploadService_GetUploadStats(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		// Empty DB — returns empty slice
		stats, err := uploadService.GetUploadStats(context.Background())
		require.NoError(tb, err)
		assert.Empty(tb, stats)

		// Seed uploads across two protocols
		uploads := []*models.Upload{
			{Hash: []byte("hash1"), Protocol: "ipfs", Size: 1024},
			{Hash: []byte("hash2"), Protocol: "ipfs", Size: 2048},
			{Hash: []byte("hash3"), Protocol: "sia", Size: 4096},
			{Hash: []byte("hash4"), Protocol: "sia", Size: 0}, // virtual object
		}
		for _, u := range uploads {
			require.NoError(tb, uploadService.SaveUpload(context.Background(), u))
		}

		stats, err = uploadService.GetUploadStats(context.Background())
		require.NoError(tb, err)
		require.Len(tb, stats, 2)

		// Build a map for deterministic lookup
		byProtocol := make(map[string]core.ProtocolUploadStat)
		for _, s := range stats {
			byProtocol[s.Protocol] = s
		}

		// IPFS: 2 uploads, 3072 bytes
		ipfsStat, ok := byProtocol["ipfs"]
		assert.True(tb, ok)
		assert.Equal(tb, uint64(2), ipfsStat.TotalUploads)
		assert.Equal(tb, uint64(3072), ipfsStat.TotalStorageBytes)

		// Sia: 2 uploads, 4096 bytes (Size=0 virtual object contributes 0)
		siaStat, ok := byProtocol["sia"]
		assert.True(tb, ok)
		assert.Equal(tb, uint64(2), siaStat.TotalUploads)
		assert.Equal(tb, uint64(4096), siaStat.TotalStorageBytes)

		// Soft-delete one IPFS upload and verify it's excluded
		require.NoError(tb, uploadService.DeleteUpload(context.Background(), "ipfs", &testStorageHash{mh: []byte("hash1")}))
		stats, err = uploadService.GetUploadStats(context.Background())
		require.NoError(tb, err)
		require.Len(tb, stats, 2)

		byProtocol = make(map[string]core.ProtocolUploadStat)
		for _, s := range stats {
			byProtocol[s.Protocol] = s
		}
		ipfsStat = byProtocol["ipfs"]
		assert.Equal(tb, uint64(1), ipfsStat.TotalUploads)
		assert.Equal(tb, uint64(2048), ipfsStat.TotalStorageBytes)

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

// Cross-user hash-match regression: Bob's SaveUpload of identical content must not steal
// Alice's provenance (UserID/UploaderIP/Size) and only fills MimeType when empty; when
// Alice unpins, only her pin row dies — Bob's pin and the upload row survive.
func TestUploadService_SaveUpload_DoesNotStealProvenanceOnHashMatch(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)
		pinService := core.GetService[core.PinService](ctx, core.PIN_SERVICE)
		require.NotNil(tb, pinService)

		protocol := "provenance_regression_protocol"
		testProto := coreTesting.NewMockProtocol(t, protocol)
		core.RegisterProtocol(protocol, testProto)

		testData := []byte("shared_content_block")
		mh, err := multihash.Sum(testData, multihash.SHA2_256, -1)
		require.NoError(tb, err)
		hash := &testStorageHash{hash: testData, mh: mh}

		// Alice uploads first and establishes provenance.
		aliceUpload := &models.Upload{
			Hash:       mh,
			Protocol:   protocol,
			UserID:     1,
			MimeType:   "image/png",
			UploaderIP: "10.0.0.1",
			Size:       1024,
		}
		require.NoError(tb, uploadService.SaveUpload(context.Background(), aliceUpload))

		// Bob uploads identical content with different provenance metadata.
		bobUpload := &models.Upload{
			Hash:       mh,
			Protocol:   protocol,
			UserID:     2,
			MimeType:   "image/jpeg",
			UploaderIP: "10.0.0.2",
			Size:       2048,
		}
		require.NoError(tb, uploadService.SaveUpload(context.Background(), bobUpload))

		// The catalog row keeps Alice's provenance; Bob's values are ignored.
		retrieved, err := uploadService.GetUpload(context.Background(), protocol, hash)
		require.NoError(tb, err)
		assert.Equal(tb, uint(1), retrieved.UserID)
		assert.Equal(tb, "10.0.0.1", retrieved.UploaderIP)
		assert.Equal(tb, uint64(1024), retrieved.Size)
		assert.Equal(tb, "image/png", retrieved.MimeType)

		// Both users pin the upload.
		alicePin := &models.Pin{UserID: 1, UploadID: retrieved.ID}
		require.NoError(tb, ctx.DB().Create(alicePin).Error)
		bobPin := &models.Pin{UserID: 2, UploadID: retrieved.ID}
		require.NoError(tb, ctx.DB().Create(bobPin).Error)

		// Alice unpins: only her pin row is deleted.
		require.NoError(tb, pinService.DeletePin(context.Background(), alicePin.ID))

		var missingPin models.Pin
		assert.ErrorIs(tb, ctx.DB().First(&missingPin, alicePin.ID).Error, gorm.ErrRecordNotFound)

		var survivingPin models.Pin
		require.NoError(tb, ctx.DB().First(&survivingPin, bobPin.ID).Error)
		assert.Equal(tb, uint(2), survivingPin.UserID)

		var survivingUpload models.Upload
		require.NoError(tb, ctx.DB().First(&survivingUpload, retrieved.ID).Error)
		assert.Equal(tb, uint(1), survivingUpload.UserID)

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService),
		coreTesting.WithServiceFactory(core.PIN_SERVICE, service.NewPinService))
}

// TestUploadService_SaveUpload_FillsMimeTypeOnlyWhenEmpty verifies that a hash
// match fills MimeType only when the existing row's MimeType is empty and
// never overwrites a non-empty value.
func TestUploadService_SaveUpload_FillsMimeTypeOnlyWhenEmpty(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		testData := []byte("mime_fill_content")
		mh, err := multihash.Sum(testData, multihash.SHA2_256, -1)
		require.NoError(tb, err)
		hash := &testStorageHash{hash: testData, mh: mh}

		// First save has an empty MimeType.
		require.NoError(tb, uploadService.SaveUpload(context.Background(), &models.Upload{
			Hash:     mh,
			Protocol: "mime_fill_protocol",
			UserID:   1,
		}))

		// Second save provides a MimeType -> it gets filled.
		require.NoError(tb, uploadService.SaveUpload(context.Background(), &models.Upload{
			Hash:     mh,
			Protocol: "mime_fill_protocol",
			UserID:   2,
			MimeType: "application/octet-stream",
		}))

		retrieved, err := uploadService.GetUpload(context.Background(), "mime_fill_protocol", hash)
		require.NoError(tb, err)
		assert.Equal(tb, "application/octet-stream", retrieved.MimeType)
		assert.Equal(tb, uint(1), retrieved.UserID)

		// Third save attempts a different MimeType -> existing value is kept.
		require.NoError(tb, uploadService.SaveUpload(context.Background(), &models.Upload{
			Hash:     mh,
			Protocol: "mime_fill_protocol",
			UserID:   3,
			MimeType: "text/plain",
		}))

		retrieved, err = uploadService.GetUpload(context.Background(), "mime_fill_protocol", hash)
		require.NoError(tb, err)
		assert.Equal(tb, "application/octet-stream", retrieved.MimeType)
		assert.Equal(tb, uint(1), retrieved.UserID)

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

// TestUploadService_DeleteUpload_RefusesWhilePinsRemain verifies that
// DeleteUpload returns the typed ErrKeyUploadStillReferenced error while pins
// reference the upload, and succeeds once no pins remain.
func TestUploadService_DeleteUpload_RefusesWhilePinsRemain(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		testData := []byte("referenced_content")
		mh, err := multihash.Sum(testData, multihash.SHA2_256, -1)
		require.NoError(tb, err)
		hash := &testStorageHash{hash: testData, mh: mh}

		require.NoError(tb, uploadService.SaveUpload(context.Background(), &models.Upload{
			Hash:     mh,
			Protocol: "referenced_protocol",
			UserID:   1,
		}))

		pin := &models.Pin{UserID: 1}
		existing, err := uploadService.GetUpload(context.Background(), "referenced_protocol", hash)
		require.NoError(tb, err)
		pin.UploadID = existing.ID
		require.NoError(tb, ctx.DB().Create(pin).Error)

		// Delete refused while a pin remains.
		err = uploadService.DeleteUpload(context.Background(), "referenced_protocol", hash)
		require.Error(tb, err)

		var accountErr *core.Error
		require.ErrorAs(tb, err, &accountErr)
		assert.Equal(tb, core.ErrKeyUploadStillReferenced, accountErr.Key)

		// The upload still exists.
		_, err = uploadService.GetUpload(context.Background(), "referenced_protocol", hash)
		require.NoError(tb, err)

		// Remove the pin, then delete succeeds.
		require.NoError(tb, ctx.DB().Delete(&models.Pin{}, pin.ID).Error)
		require.NoError(tb, uploadService.DeleteUpload(context.Background(), "referenced_protocol", hash))

		_, err = uploadService.GetUpload(context.Background(), "referenced_protocol", hash)
		assert.ErrorIs(tb, err, gorm.ErrRecordNotFound)

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

// TestUploadService_GetUpload_ProtocolScopedResolution verifies that the same
// hash under two protocols resolves to distinct uploads, and that a third
// protocol does not resolve either row.
func TestUploadService_GetUpload_ProtocolScopedResolution(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		testData := []byte("same_bytes_two_protocols")
		mh, err := multihash.Sum(testData, multihash.SHA2_256, -1)
		require.NoError(tb, err)
		hash := &testStorageHash{hash: testData, mh: mh}

		require.NoError(tb, uploadService.SaveUpload(context.Background(), &models.Upload{
			Hash:     mh,
			Protocol: "protocol_a",
			UserID:   1,
		}))
		require.NoError(tb, uploadService.SaveUpload(context.Background(), &models.Upload{
			Hash:     mh,
			Protocol: "protocol_b",
			UserID:   2,
		}))

		fromA, err := uploadService.GetUpload(context.Background(), "protocol_a", hash)
		require.NoError(tb, err)
		fromB, err := uploadService.GetUpload(context.Background(), "protocol_b", hash)
		require.NoError(tb, err)

		assert.NotEqual(tb, fromA.ID, fromB.ID)
		assert.Equal(tb, uint(1), fromA.UserID)
		assert.Equal(tb, "protocol_a", fromA.Protocol)
		assert.Equal(tb, uint(2), fromB.UserID)
		assert.Equal(tb, "protocol_b", fromB.Protocol)

		// Unknown protocol does not resolve either upload.
		_, err = uploadService.GetUpload(context.Background(), "protocol_c", hash)
		assert.ErrorIs(tb, err, gorm.ErrRecordNotFound)

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

// Regression gate for the duplicate-race fix: UNIQUE(protocol, hash, is_active) must reject
// a second ACTIVE row at the database level; legacy idx_upload_hash_deleted_at never enforced
// this because deleted_at is NULL for active rows and engines treat NULLs as distinct.
func TestUploadService_SaveUpload_DuplicateActiveCreateRejected(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		mh, err := multihash.Sum([]byte("dup_gate_hash"), multihash.SHA2_256, -1)
		require.NoError(tb, err)

		first := &models.Upload{Hash: mh, Protocol: "dup_gate_protocol"}
		require.NoError(tb, ctx.DB().Create(first).Error)

		second := &models.Upload{Hash: mh, Protocol: "dup_gate_protocol"}
		err = ctx.DB().Create(second).Error
		assert.Error(tb, err, "duplicate active (protocol, hash) must be rejected by the unique index")

		var count int64
		require.NoError(tb, ctx.DB().Model(&models.Upload{}).
			Where(&models.Upload{Hash: mh, Protocol: "dup_gate_protocol"}).
			Count(&count).Error)
		assert.Equal(tb, int64(1), count, "exactly one active row must exist for the pair")

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}

// Race-loser semantics: two concurrent SaveUpload calls for the same (hash, protocol) both
// succeed and receive the winner's ID; one row survives with one caller's provenance intact.
// SQLite serializes writers, so this documents semantics rather than proving the MySQL window.
func TestUploadService_SaveUpload_ConcurrentSameHash(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		uploadService := core.GetService[core.UploadService](ctx, core.UPLOAD_SERVICE)
		require.NotNil(tb, uploadService)

		// The harness DSN has no busy_timeout, so concurrent transactions can surface SQLITE_BUSY
		// at commit instead of queueing; a single pooled connection serializes deterministically —
		// the second transaction runs only after the first commits, which is what's documented.
		sqlDB, err := ctx.DB().DB()
		require.NoError(tb, err)
		sqlDB.SetMaxOpenConns(1)

		mh, err := multihash.Sum([]byte("race_hash"), multihash.SHA2_256, -1)
		require.NoError(tb, err)

		uploads := []*models.Upload{
			{Hash: mh, Protocol: "race_protocol", UserID: 1, MimeType: "m-first", UploaderIP: "10.0.0.1", Size: 100},
			{Hash: mh, Protocol: "race_protocol", UserID: 2, MimeType: "m-second", UploaderIP: "10.0.0.2", Size: 200},
		}

		var wg sync.WaitGroup
		errs := make([]error, len(uploads))
		for i := range uploads {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				errs[idx] = uploadService.SaveUpload(context.Background(), uploads[idx])
			}(i)
		}
		wg.Wait()

		assert.NoError(tb, errs[0], "first caller must succeed")
		assert.NoError(tb, errs[1], "concurrent caller must recover to the winner's row, not error")
		assert.NotZero(tb, uploads[0].ID)
		assert.Equal(tb, uploads[0].ID, uploads[1].ID, "both callers must receive the same upload ID")

		var count int64
		require.NoError(tb, ctx.DB().Model(&models.Upload{}).
			Where(&models.Upload{Hash: mh, Protocol: "race_protocol"}).
			Count(&count).Error)
		assert.Equal(tb, int64(1), count, "exactly one row must exist for the pair")

		var row models.Upload
		require.NoError(tb, ctx.DB().
			Where(&models.Upload{Hash: mh, Protocol: "race_protocol"}).
			First(&row).Error)

		// Write-once provenance: the surviving row must carry one caller's
		// provenance intact, never a mix of the two.
		if row.UserID == 1 {
			assert.Equal(tb, "m-first", row.MimeType)
			assert.Equal(tb, "10.0.0.1", row.UploaderIP)
			assert.Equal(tb, uint64(100), row.Size)
		} else {
			assert.Equal(tb, uint(2), row.UserID)
			assert.Equal(tb, "m-second", row.MimeType)
			assert.Equal(tb, "10.0.0.2", row.UploaderIP)
			assert.Equal(tb, uint64(200), row.Size)
		}

	}, coreTesting.WithServiceFactory(core.UPLOAD_SERVICE, service.NewMetadataService))
}
