package models

import (
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func init() {
	registerModel(&RenterObject{})
}

// RenterObjectStatus tracks the storage-record state of a stored object. Upload
// provenance lives in uploads and pins, not in this record.
type RenterObjectStatus string

const (
	// RenterObjectStatusStaged: object data is in the staging backend, awaiting
	// packing into a slab by the background loop.
	RenterObjectStatusStaged RenterObjectStatus = "staged"
	// RenterObjectStatusPacking: the packing loop has picked up the object and is
	// uploading it. DeleteObject must not touch staging data in this state.
	RenterObjectStatusPacking RenterObjectStatus = "packing"
	// RenterObjectStatusUploaded: the object has been uploaded and pinned to Sia.
	// SiaObjectID and SealedData are populated; StagingKey is cleared.
	RenterObjectStatusUploaded RenterObjectStatus = "uploaded"
	// RenterObjectStatusDeleting: the object is being deleted. The packing loop
	// must not update it.
	RenterObjectStatusDeleting RenterObjectStatus = "deleting"
)

// RenterObject records sealed data and upload state for one (protocol, object_key).
// CAS on Status keeps the packing loop and DeleteObject from racing. The row is the canonical
// content record: deletes that carry content provenance keep it alive while any reference
// remains (an active pin in the portal database, or any upload row under the same key) and
// remove it only at zero references; deletes without provenance remove the row outright.
type RenterObject struct {
	gorm.Model
	Protocol    string `gorm:"uniqueIndex:idx_renter_object_key"`
	Bucket      string
	ObjectKey   string `gorm:"uniqueIndex:idx_renter_object_key"`
	Size        int64  // object size in bytes
	SiaObjectID string // SDK object ID (types.Hash256 hex). Empty = staged.
	StagingKey  string // StagingBackend key. Empty = uploaded.
	// SealedData is the canonical portable record: app-key sealed, so it reconstructs
	// independently of any space; copies pinned into a space wrap to the space key.
	SealedData datatypes.JSON
	Status     RenterObjectStatus // record state: staged, packing, uploaded, deleting
}

func (RenterObject) TableName() string { return "renter_objects" }
