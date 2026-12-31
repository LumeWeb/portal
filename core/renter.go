package core

import (
	"context"
	"errors"
	"io"
	"time"

	"go.lumeweb.com/portal/db/models"
)

const RENTER_SERVICE = "renter"

type ReaderFactory func(start uint, end uint) (io.ReadCloser, error)
type UploadIDHandler func(uploadID string)

// ErrUploadUserRequired is returned when a space-routed operation lacks user identity.
// Shared spaces are keyed per (user, protocol), so anonymous callers have no
// destination; user identity does not flow through context or StorageUploadRequest.
var ErrUploadUserRequired = errors.New("multipart upload requires a user identity (params.UserID) for space provisioning")

type MultipartUploadParams struct {
	ReaderFactory ReaderFactory
	// UserID identifies the uploading portal user; every multipart upload routes
	// through that user's shared space for Bucket's protocol (provisioned via
	// RenterService.EnsureSpace). Uploads without a user are rejected.
	UserID   uint
	Bucket   string
	FileName string
	Size     uint64
	Hash     []byte // multihash bytes for dedup lookup
}

// DownloadRange specifies a byte range for partial object downloads.
// Offset is the starting byte position (0-indexed).
// Length is the number of bytes to download. If 0, downloads from Offset to end.
type DownloadRange struct {
	Offset int64
	Length int64
}

// DownloadOptions configures object download behavior.
type DownloadOptions struct {
	Range *DownloadRange
	// OwnerUserID, when non-zero, makes the renter prefer the owner's shared space
	// for bucket's protocol when a renter_spaces row exists; it falls back to the
	// account path otherwise (legacy pre-backfill rows, lookup failure, zero value).
	OwnerUserID uint
}

// ObjectMetadata represents metadata for a stored object.
type ObjectMetadata struct {
	Bucket  string
	Key     string
	Size    int64
	ETag    string
	ModTime time.Time
}

type RenterHostFilterMode string

// SharedObject contains all the metadata necessary to retrieve and decrypt
// an object without additional account context. Each slab includes its own
// unencrypted EncryptionKey, so a consumer can fetch and decrypt sectors
// directly from the Sia network using the slab layout and sector roots.
//
// DataKey is the object-level data key used to decrypt the slab data after
// it has been reassembled. It is returned unencrypted so consumers can
// decrypt the content without access to the indexer or app key.
type SharedObject struct {
	Slabs   []SlabSlice `json:"slabs"`
	DataKey [32]byte    `json:"data_key"`
}

// SlabSlice represents a slice of a slab that is part of an object.
type SlabSlice struct {
	Version       uint8          `json:"version"`
	EncryptionKey [32]byte       `json:"encryption_key"`
	MinShards     uint           `json:"min_shards"`
	Sectors       []PinnedSector `json:"sectors"`
	Offset        uint32         `json:"offset"`
	Length        uint32         `json:"length"`
}

// PinnedSector is a sector that has been pinned to a host.
type PinnedSector struct {
	Root    [32]byte `json:"root"`
	HostKey [32]byte `json:"host_key"`
}

type RenterService interface {
	CreateBucketIfNotExists(bucket string) error
	UploadObject(ctx context.Context, file io.Reader, bucket string, fileName string, hash []byte) error
	GetObject(ctx context.Context, bucket string, fileName string, options DownloadOptions) (io.ReadCloser, error)
	GetObjectMetadata(ctx context.Context, bucket string, fileName string) (*ObjectMetadata, error)
	DeleteObjectMetadata(ctx context.Context, bucket string, fileName string) error
	UploadExists(ctx context.Context, bucket string, fileName string) (bool, *models.RenterObject, error)
	UploadObjectMultipart(ctx context.Context, params *MultipartUploadParams) error
	// EnsureSpace returns the user's shared space for protocol, provisioning it
	// on the indexer and persisting a RenterSpace row when absent. Idempotent, with
	// concurrent first calls settling on one row via (user_id, protocol).
	EnsureSpace(ctx context.Context, userID uint, protocol string) (*models.RenterSpace, error)
	DeleteObject(ctx context.Context, bucket string, fileName string) error
	// DeleteObjectForUser deletes an artifact via userID's shared space when a
	// renter_spaces row exists for (userID, bucket), else the account path. Used by
	// reclaim flows carrying upload provenance; staged rows are unaffected.
	DeleteObjectForUser(ctx context.Context, userID uint, bucket string, fileName string) error
	// ImportObjectToSpace pins a stored object into userID's space for protocol from
	// its sealed record, reconstructed with the app key. It moves no bytes through an
	// upload and deletes nothing; objects already in that space are skipped.
	ImportObjectToSpace(ctx context.Context, userID uint, protocol string, objectKey []byte) error
	// ObjectStored reports whether an importable sealed record exists for
	// (protocol, objectKey); true exactly when ImportObjectToSpace would proceed.
	ObjectStored(ctx context.Context, protocol string, objectKey []byte) (bool, error)
	// ObjectExistsInSpace reports whether (protocol, objectKey) is already pinned into userID's
	// space. Read-only; never provisions or pins. Missing/staged rows, no space for the protocol,
	// absent objects, and lookup errors report false (logged); infrastructure failures surface.
	ObjectExistsInSpace(ctx context.Context, userID uint, protocol string, objectKey []byte) (bool, error)
	// ObjectsExistInSpace reports which of objectKeys are already in userID's space, verdicts parallel
	// to input. Read-only batch check: one ledger query and one space handle per call; missing or
	// malformed rows and lookup errors report false for that key only.
	ObjectsExistInSpace(ctx context.Context, userID uint, protocol string, objectKeys [][]byte) ([]bool, error)
	SlabSize(ctx context.Context) (uint64, error)
	SharedObject(ctx context.Context, bucket string, fileName string) (*SharedObject, *models.RenterObject, error)

	Service
}
