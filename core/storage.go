package core

import (
	"context"
	"errors"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"go.lumeweb.com/portal/db/models"
	"io"
	"time"
)

var _ StorageHash = (*StorageHashDefault)(nil)

type StorageUploadStatus string

const (
	STORAGE_SERVICE        = "storage"
	TEMPORARY_UPLOADS_PATH = "uploads"
)

const (
	StorageUploadStatusUnknown    StorageUploadStatus = "unknown"
	StorageUploadStatusProcessing StorageUploadStatus = "processing"
	StorageUploadStatusActive     StorageUploadStatus = "completed"
)

// S3TempUploadOptions represents options for S3 temporary uploads
type S3TempUploadOptions struct {
	UploadID string
}

// WithS3TempUploadID sets a custom upload ID for the temporary upload
func WithS3TempUploadID(id string) func(*S3TempUploadOptions) {
	return func(opts *S3TempUploadOptions) {
		opts.UploadID = id
	}
}

var (
	ErrProofNotSupported = errors.New("protocol does not support proofs")
	ErrInvalidHashFormat = errors.New("could not parse hash string: not a valid multihash format")
)

type FileNameEncoderFunc func([]byte) string

type StorageProtocol interface {
	Name() string
	EncodeFileName(StorageHash) string
	Hash(r io.Reader, size uint64) (StorageHash, error)
}

type StorageUploadRequest interface {
	Protocol() StorageProtocol
	SetProtocol(StorageProtocol)
	Data() io.ReadSeeker
	SetData(io.ReadSeeker)
	Size() uint64
	SetSize(uint64)
	MuParams() *MultipartUploadParams
	SetMuParams(*MultipartUploadParams)
	Hash() StorageHash
	SetHash(StorageHash)
	SetHashTypes(types []uint64)
	HashTypes() []uint64
	SetHashes(hashes []StorageHash)
	Hashes() []StorageHash
}

// StorageUploadOption defines a function to configure StorageUploadRequest
type StorageOption struct {
	Start             int64
	SkipMetadataCheck bool
}

type StorageOptionFunc func(*StorageOption)

type StorageUploadOption func(StorageUploadRequest)

// WithProtocol sets the protocol for the upload request
func StorageUploadWithProtocol(protocol StorageProtocol) StorageUploadOption {
	return func(r StorageUploadRequest) {
		r.SetProtocol(protocol)
	}
}

// WithData sets the data for the upload request
func StorageUploadWithData(data io.ReadSeeker) StorageUploadOption {
	return func(r StorageUploadRequest) {
		r.SetData(data)
	}
}

// WithSize sets the size for the upload request
func StorageUploadWithSize(size uint64) StorageUploadOption {
	return func(r StorageUploadRequest) {
		r.SetSize(size)
	}
}

// WithMultipartUploadParams sets the multipart upload parameters for the upload request
func StorageUploadWithMultipartUploadParams(params *MultipartUploadParams) StorageUploadOption {
	return func(r StorageUploadRequest) {
		r.SetMuParams(params)
	}
}

// WithProof sets the proof for the upload request
func StorageUploadWithProof(proof StorageHash) StorageUploadOption {
	return func(r StorageUploadRequest) {
		r.SetHash(proof)
	}
}

// WithStart sets the start offset for download operations
func StorageDownloadWithStart(start int64) StorageOptionFunc {
	return func(o *StorageOption) {
		o.Start = start
	}
}

// WithSkipMetadataCheck skips the upload metadata check
func StorageDownloadWithSkipMetadataCheck(skip bool) StorageOptionFunc {
	return func(o *StorageOption) {
		o.SkipMetadataCheck = skip
	}
}

type StorageService interface {
	UploadObject(ctx context.Context, request StorageUploadRequest) (*models.Upload, error)
	S3Upload(ctx context.Context, bucket string, key string, data io.Reader) error
	S3Delete(ctx context.Context, bucket string, key string) error
	UploadObjectProof(ctx context.Context, protocol StorageProtocol, data io.ReadSeeker, proof StorageHash, size uint64) error
	DownloadObject(ctx context.Context, protocol StorageProtocol, objectHash StorageHash, start int64) (io.ReadCloser, error)
	DownloadObjectWithOptions(ctx context.Context, protocol StorageProtocol, objectHash StorageHash, opts ...StorageOptionFunc) (io.ReadCloser, error)
	DownloadObjectProof(ctx context.Context, protocol StorageProtocol, objectHash StorageHash) (io.ReadCloser, error)
	DeleteObject(ctx context.Context, protocol StorageProtocol, objectHash StorageHash) error
	DeleteObjectProof(ctx context.Context, protocol StorageProtocol, objectHash StorageHash) error
	// ImportObject pins a stored object into userID's shared space for protocol
	// from its sealed record — zero bytes move through an upload, so the artifact
	// keeps first-wins provenance. Idempotent; objects already in the space are
	// skipped. userID must be non-zero.
	ImportObject(ctx context.Context, userID uint, protocol StorageProtocol, hash StorageHash) error
	// DeleteObjectForUser deletes via userID's shared space when a (userID,
	// protocol) space row exists, else via the account path — this expresses
	// "remove from one space only". ON DELETE RESTRICT on shared slabs keeps
	// canonical bytes alive while any other reference exists; DeleteObject is
	// the provenance-free reclaim variant.
	DeleteObjectForUser(ctx context.Context, userID uint, protocol StorageProtocol, hash StorageHash) error
	S3Client(ctx context.Context) (*s3.Client, error)
	S3Download(ctx context.Context, bucket string, key string) (io.ReadSeekCloser, error)
	S3MultipartUpload(ctx context.Context, data io.ReadCloser, bucket, key string, size uint64) error
	S3TemporaryUpload(ctx context.Context, data io.ReadCloser, size uint64, protocol StorageProtocol, opts ...func(*S3TempUploadOptions)) (string, error)
	S3GetTemporaryUpload(ctx context.Context, protocol StorageProtocol, uploadId string) (io.ReadSeekCloser, error)
	S3DeleteTemporaryUpload(ctx context.Context, protocol StorageProtocol, uploadId string) error
	S3TemporaryUploadExists(ctx context.Context, protocol StorageProtocol, uploadId string) (bool, error)
	S3Exists(ctx context.Context, bucket string, key string) (bool, error)
	UploadStatus(ctx context.Context, protocol StorageProtocol, objectName string) (StorageUploadStatus, *time.Time, error)
	GetTemporaryUploadDir(protocol StorageProtocol) string
	GetTemporaryUploadPath(protocol StorageProtocol, uploadId string) string

	Service
}
