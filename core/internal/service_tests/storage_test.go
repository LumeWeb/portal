package service_tests

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	multihash "github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/mock"
	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	coreMocks "go.lumeweb.com/portal/core/testing/mocks"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStorageService_UploadObject(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		// Mock protocol
		mockProtocol := coreTesting.NewMockProtocol(t, "testprotocol")

		// Test data
		testData := bytes.NewReader([]byte("test data"))

		// Create upload request
		uploadRequest := service.NewStorageUploadRequest(
			core.StorageUploadWithProtocol(mockProtocol),
			core.StorageUploadWithData(testData),
			core.StorageUploadWithSize(uint64(testData.Len())),
		)

		// Call UploadObject
		_, err := storageService.UploadObject(context.Background(), uploadRequest)
		assert.Error(tb, err)

	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

func TestStorageService_DownloadObject(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		// Mock protocol
		mockProtocol := coreTesting.NewMockProtocol(t, "testprotocol")

		// Mock storage hash
		mockStorageHash := coreTesting.NewMockStorageHash()

		// Create a test upload
		upload := &models.Upload{
			Protocol: "testprotocol",
			Hash:     []byte("test_hash"),
			Size:     100,
		}
		err := ctx.DB().Create(upload).Error
		require.NoError(tb, err)

		// Setup mock services
		uploadService := coreTesting.GetMockUploadService(ctx)
		uploadService.EXPECT().GetUpload(mock.Anything, "testprotocol", mockStorageHash).Return(upload, nil)

		renterService := coreTesting.GetMockRenterService(ctx)
		renterService.EXPECT().GetObject(
			mock.Anything,
			mockProtocol.Name(),
			mockStorageHash.String(),
			mock.AnythingOfType("core.DownloadOptions"),
		).Return(io.NopCloser(bytes.NewReader([]byte{})), nil)

		// Call DownloadObject
		_, err = storageService.DownloadObject(context.Background(), mockProtocol, mockStorageHash, 0)
		assert.NoError(tb, err)

	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

func TestStorageService_DeleteObject(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		// Mock protocol
		mockProtocol := coreTesting.NewMockProtocol(t, "testprotocol")

		// Mock storage hash
		mockStorageHash := coreTesting.NewMockStorageHash()

		// Setup mock RenterService
		renterService := coreTesting.GetMockRenterService(ctx)
		renterService.EXPECT().DeleteObject(mock.Anything, mockProtocol.Name(), mockStorageHash.String()).Return(nil)

		// Call DeleteObject
		err := storageService.DeleteObject(context.Background(), mockProtocol, mockStorageHash)
		assert.NoError(tb, err)

	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

const (
	spaceTestUserID      = uint(7)
	spaceTestProtoName   = "testprotocol"
	spaceTestEncodedName = "encoded-space-object"
)

// spaceTestHash builds a real StorageHash so String()/Multihash() behave like
// production hashes (span attributes and models.Upload.Hash depend on them).
func spaceTestHash(tb coreTesting.TB) core.StorageHash {
	tb.Helper()
	mh, err := multihash.Sum([]byte("space-test-object-content"), multihash.SHA2_256, -1)
	require.NoError(tb, err)
	return core.NewStorageHashFromMultihash(mh, 0, nil)
}

// spaceTestProtocol returns a protocol whose EncodeFileName yields a stable,
// known filename so tests can assert the exact objectKey bytes.
func spaceTestProtocol(tb coreTesting.TB) *coreTesting.MockProtocol {
	tb.Helper()
	proto := coreTesting.NewMockProtocol(tb, spaceTestProtoName)
	proto.EncodeFileNameFunc = func(core.StorageHash) string { return spaceTestEncodedName }
	return proto
}

func spaceTestMultipartParams(userID uint) *core.MultipartUploadParams {
	return &core.MultipartUploadParams{
		UserID: userID,
		ReaderFactory: func(_, _ uint) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader([]byte("multipart-space-content"))), nil
		},
	}
}

// TestStorageService_UploadObject_CacheHit_SpaceImport verifies that a global
// dedup hit carrying a MuParams UserID imports the object into the user's
// space exactly once (zero bytes moved, metadata-first, write-once provenance)
// and returns the existing upload metadata without any multipart upload.
func TestStorageService_UploadObject_CacheHit_SpaceImport(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		mockProtocol := spaceTestProtocol(tb)
		hash := spaceTestHash(tb)
		existing := &models.Upload{ID: 99, Protocol: spaceTestProtoName, Size: 27}

		uploadService := coreTesting.GetMockUploadService(ctx)
		uploadService.EXPECT().GetUpload(mock.Anything, spaceTestProtoName, hash).Return(existing, nil)

		// The import must use the same encoded-key bytes the miss path and the
		// renter indexer rows use (protocol.EncodeFileName output).
		renterService := coreTesting.GetMockRenterService(ctx)
		renterService.EXPECT().ImportObjectToSpace(
			mock.Anything,
			spaceTestUserID,
			spaceTestProtoName,
			[]byte(spaceTestEncodedName),
		).Return(nil).Once()

		request := service.NewStorageUploadRequest(
			core.StorageUploadWithProtocol(mockProtocol),
			core.StorageUploadWithData(bytes.NewReader([]byte("cached-space-content"))),
			core.StorageUploadWithSize(27),
			core.StorageUploadWithProof(hash),
			core.StorageUploadWithMultipartUploadParams(spaceTestMultipartParams(spaceTestUserID)),
		)

		meta, err := storageService.UploadObject(context.Background(), request)
		require.NoError(tb, err)
		assert.Same(tb, existing, meta, "cache hit must return the existing upload metadata")

		renterService.AssertExpectations(tb)
		// Dedup hit must not move bytes or create a new upload row.
		renterService.AssertNotCalled(tb, "UploadObjectMultipart", mock.Anything, mock.Anything)
		renterService.AssertNotCalled(tb, "CreateBucketIfNotExists", mock.Anything)
		renterService.AssertNotCalled(tb, "UploadObject", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

// TestStorageService_UploadObject_CacheHit_SpaceImportFailure verifies the
// best-effort contract: when the space import fails the upload still succeeds
// and returns the existing metadata (a warning is logged); dedup provenance is
// untouched because no new bytes are stored.
func TestStorageService_UploadObject_CacheHit_SpaceImportFailure(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		mockProtocol := spaceTestProtocol(tb)
		hash := spaceTestHash(tb)
		existing := &models.Upload{ID: 99, Protocol: spaceTestProtoName, Size: 27}

		uploadService := coreTesting.GetMockUploadService(ctx)
		uploadService.EXPECT().GetUpload(mock.Anything, spaceTestProtoName, hash).Return(existing, nil)

		renterService := coreTesting.GetMockRenterService(ctx)
		renterService.EXPECT().ImportObjectToSpace(
			mock.Anything,
			spaceTestUserID,
			spaceTestProtoName,
			[]byte(spaceTestEncodedName),
		).Return(errors.New("space import unavailable"))

		request := service.NewStorageUploadRequest(
			core.StorageUploadWithProtocol(mockProtocol),
			core.StorageUploadWithData(bytes.NewReader([]byte("cached-space-content"))),
			core.StorageUploadWithSize(27),
			core.StorageUploadWithProof(hash),
			core.StorageUploadWithMultipartUploadParams(spaceTestMultipartParams(spaceTestUserID)),
		)

		meta, err := storageService.UploadObject(context.Background(), request)
		require.NoError(tb, err, "space import failure must not fail the upload")
		assert.Same(tb, existing, meta)

		renterService.AssertExpectations(tb)
		renterService.AssertNotCalled(tb, "UploadObjectMultipart", mock.Anything, mock.Anything)
	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

// TestStorageService_UploadObject_CacheHit_NoMuParams verifies legacy behavior:
// a cache hit without MuParams (or with UserID == 0) returns the existing
// metadata and never touches space membership.
func TestStorageService_UploadObject_CacheHit_NoMuParams(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		mockProtocol := spaceTestProtocol(tb)
		hash := spaceTestHash(tb)
		existing := &models.Upload{ID: 99, Protocol: spaceTestProtoName, Size: 27}

		uploadService := coreTesting.GetMockUploadService(ctx)
		uploadService.EXPECT().GetUpload(mock.Anything, spaceTestProtoName, hash).Return(existing, nil)

		renterService := coreTesting.GetMockRenterService(ctx)

		// No MuParams option at all: legacy account-path callers are unaffected.
		requestNoMuParams := service.NewStorageUploadRequest(
			core.StorageUploadWithProtocol(mockProtocol),
			core.StorageUploadWithData(bytes.NewReader([]byte("cached-space-content"))),
			core.StorageUploadWithSize(27),
			core.StorageUploadWithProof(hash),
		)
		meta, err := storageService.UploadObject(context.Background(), requestNoMuParams)
		require.NoError(tb, err)
		assert.Same(tb, existing, meta)

		// MuParams present but UserID == 0: gating must not import either.
		zeroUserRequest := service.NewStorageUploadRequest(
			core.StorageUploadWithProtocol(mockProtocol),
			core.StorageUploadWithData(bytes.NewReader([]byte("cached-space-content"))),
			core.StorageUploadWithSize(27),
			core.StorageUploadWithProof(hash),
			core.StorageUploadWithMultipartUploadParams(spaceTestMultipartParams(0)),
		)
		metaZero, err := storageService.UploadObject(context.Background(), zeroUserRequest)
		require.NoError(tb, err)
		assert.Same(tb, existing, metaZero)

		renterService.AssertNotCalled(tb, "ImportObjectToSpace", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		renterService.AssertNotCalled(tb, "UploadObjectMultipart", mock.Anything, mock.Anything)
	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

// TestStorageService_UploadObject_Miss_UserPathUnchanged verifies that a cache
// miss with a MuParams UserID still goes through the existing multipart upload
// path (which performs its own space import inside RenterService) with the
// encoded filename and user ID preserved.
func TestStorageService_UploadObject_Miss_UserPathUnchanged(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		mockProtocol := spaceTestProtocol(tb)
		hash := spaceTestHash(tb)

		uploadService := coreTesting.GetMockUploadService(ctx)
		uploadService.EXPECT().GetUpload(mock.Anything, spaceTestProtoName, hash).Return(nil, errors.New("record not found"))

		renterService := coreTesting.GetMockRenterService(ctx)
		renterService.EXPECT().CreateBucketIfNotExists(spaceTestProtoName).Return(nil)
		renterService.EXPECT().UploadObjectMultipart(mock.Anything, mock.MatchedBy(func(params *core.MultipartUploadParams) bool {
			return params != nil &&
				params.UserID == spaceTestUserID &&
				params.Bucket == spaceTestProtoName &&
				params.FileName == spaceTestEncodedName &&
				params.Size == 27 &&
				bytes.Equal(params.Hash, hash.Multihash())
		})).Return(nil).Once()

		request := service.NewStorageUploadRequest(
			core.StorageUploadWithProtocol(mockProtocol),
			core.StorageUploadWithData(bytes.NewReader([]byte("multipart-space-content"))),
			core.StorageUploadWithSize(27),
			core.StorageUploadWithProof(hash),
			core.StorageUploadWithMultipartUploadParams(spaceTestMultipartParams(spaceTestUserID)),
		)

		meta, err := storageService.UploadObject(context.Background(), request)
		require.NoError(tb, err)
		require.NotNil(tb, meta)
		assert.Equal(tb, spaceTestProtoName, meta.Protocol)
		assert.Equal(tb, uint64(27), meta.Size)

		renterService.AssertExpectations(tb)
		// The facade must not import separately on the miss path; RenterService
		// already imports as part of UploadObjectMultipart.
		renterService.AssertNotCalled(tb, "ImportObjectToSpace", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

// TestStorageService_ImportObject verifies ImportObject delegates to
// RenterService.ImportObjectToSpace with the EncodeFileName-based key and
// propagates errors unchanged.
func TestStorageService_ImportObject(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		mockProtocol := spaceTestProtocol(tb)
		hash := spaceTestHash(tb)

		renterService := coreTesting.GetMockRenterService(ctx)
		renterService.EXPECT().ImportObjectToSpace(
			mock.Anything,
			spaceTestUserID,
			spaceTestProtoName,
			[]byte(spaceTestEncodedName),
		).Return(nil).Once()

		err := storageService.ImportObject(context.Background(), spaceTestUserID, mockProtocol, hash)
		require.NoError(tb, err)

		renterService.AssertExpectations(tb)
	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

// TestStorageService_ImportObject_Error verifies error propagation.
func TestStorageService_ImportObject_Error(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		mockProtocol := spaceTestProtocol(tb)
		hash := spaceTestHash(tb)
		importErr := errors.New("object not importable")

		renterService := coreTesting.GetMockRenterService(ctx)
		renterService.EXPECT().ImportObjectToSpace(
			mock.Anything,
			spaceTestUserID,
			spaceTestProtoName,
			[]byte(spaceTestEncodedName),
		).Return(importErr)

		err := storageService.ImportObject(context.Background(), spaceTestUserID, mockProtocol, hash)
		assert.ErrorIs(tb, err, importErr)
	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

// freshRenterOption replaces the default renter mock (which carries lenient
// DeleteObject/DeleteObjectForUser expectations) with a bare generated mock so
// strict expectations are not shadowed. Must precede the storage service
// factory because StorageServiceDefault grabs its renter at startup.
func freshRenterOption() coreTesting.TestContextBuilderOption {
	return coreTesting.WithMockService(core.RENTER_SERVICE, func(tb coreTesting.TB, _ coreTesting.TestContext) any {
		return coreMocks.NewMockRenterService(tb)
	})
}

// TestStorageService_DeleteObjectForUser verifies the user-scoped delete
// delegates to RenterService.DeleteObjectForUser with the EncodeFileName-based
// key and propagates errors unchanged.
func TestStorageService_DeleteObjectForUser(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		mockProtocol := spaceTestProtocol(tb)
		hash := spaceTestHash(tb)

		renterService := coreTesting.GetMockRenterService(ctx)
		renterService.EXPECT().DeleteObjectForUser(
			mock.Anything,
			spaceTestUserID,
			spaceTestProtoName,
			spaceTestEncodedName,
		).Return(nil).Once()

		err := storageService.DeleteObjectForUser(context.Background(), spaceTestUserID, mockProtocol, hash)
		require.NoError(tb, err)

		renterService.AssertExpectations(tb)
	}, freshRenterOption(),
		coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

// TestStorageService_DeleteObjectForUser_Error verifies error propagation.
func TestStorageService_DeleteObjectForUser_Error(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		mockProtocol := spaceTestProtocol(tb)
		hash := spaceTestHash(tb)
		deleteErr := errors.New("delete failed")

		renterService := coreTesting.GetMockRenterService(ctx)
		renterService.EXPECT().DeleteObjectForUser(
			mock.Anything,
			spaceTestUserID,
			spaceTestProtoName,
			spaceTestEncodedName,
		).Return(deleteErr)

		err := storageService.DeleteObjectForUser(context.Background(), spaceTestUserID, mockProtocol, hash)
		assert.ErrorIs(tb, err, deleteErr)
	}, freshRenterOption(),
		coreTesting.WithServiceFactory(core.STORAGE_SERVICE, service.NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, service.NewUserService))
}

/*
func TestStorageService_S3Upload(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		// Mock S3 client
		mockS3 := coreTesting.NewMockS3Client()
		mockS3.EXPECT().PutObject(mock.Anything, mock.Anything).Return(&s3.PutObjectOutput{}, nil)

		// Test data
		testData := bytes.NewReader([]byte("test data"))

		// Test upload
		err := storageService.S3Upload(context.Background(), "test-bucket", "test-key", testData)
		assert.NoError(tb, err)

	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, NewUserService))
}

func TestStorageService_S3Download(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		// Mock S3 client
		mockS3 := coreTesting.NewMockS3Client()
		mockS3.EXPECT().GetObject(mock.Anything, mock.Anything).Return(&s3.GetObjectOutput{
			Body: io.NopCloser(bytes.NewReader([]byte("test data"))),
		}, nil)

		// Test download
		reader, err := storageService.S3Download(context.Background(), "test-bucket", "test-key")
		assert.NoError(tb, err)
		assert.NotNil(tb, reader)
		defer reader.Close()

		data, err := io.ReadAll(reader)
		assert.NoError(tb, err)
		assert.Equal(t, []byte("test data"), data)

	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, NewUserService))
}

func TestStorageService_S3Delete(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		// Mock S3 client
		mockS3 := coreTesting.NewMockS3Client()
		mockS3.EXPECT().DeleteObject(mock.Anything, mock.Anything).Return(&s3.DeleteObjectOutput{}, nil)

		// Test delete
		err := storageService.S3Delete(context.Background(), "test-bucket", "test-key")
		assert.NoError(tb, err)

	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, NewUserService))
}

func TestStorageService_S3MultipartUpload(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		storageService := core.GetService[core.StorageService](ctx, core.STORAGE_SERVICE)
		require.NotNil(tb, storageService)

		// Mock S3 client
		mockS3 := coreTesting.NewMockS3Client()
		mockS3.EXPECT().CreateMultipartUpload(mock.Anything, mock.Anything).Return(&s3.CreateMultipartUploadOutput{
			UploadId: aws.String("test-upload-id"),
		}, nil)
		mockS3.EXPECT().UploadPart(mock.Anything, mock.Anything).Return(&s3.UploadPartOutput{
			ETag: aws.String("test-etag"),
		}, nil)
		mockS3.EXPECT().CompleteMultipartUpload(mock.Anything, mock.Anything).Return(&s3.CompleteMultipartUploadOutput{}, nil)

		// Test data
		testData := io.NopCloser(bytes.NewReader([]byte("test data")))

		// Test multipart upload
		err := storageService.S3MultipartUpload(context.Background(), testData, "test-bucket", "test-key", 9)
		assert.NoError(tb, err)

	}, coreTesting.WithServiceFactory(core.STORAGE_SERVICE, NewStorageService),
		coreTesting.WithServiceFactory(core.USER_SERVICE, NewUserService))
}
*/
