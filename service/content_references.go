package service

import (
	"context"
	"fmt"

	mh "github.com/multiformats/go-multihash"

	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db/models"
	"gorm.io/gorm"
)

// contentHashDeleter is the renter-side capability for deletes that carry upload provenance.
// In-repo callers (storage service, reclaim cron) route through it so the reference guard can
// resolve references by (protocol, hash). It is deliberately not part of core.RenterService:
// adding the method would break external implementers and force mock regeneration. A renter
// implementation without the capability falls back to the plain interface methods, which run
// the same delete flow without the guard.
type contentHashDeleter interface {
	DeleteObjectWithProvenance(ctx context.Context, ownerUserID uint, bucket string, fileName string, contentHash mh.Multihash) error
}

var _ contentHashDeleter = (*RenterService)(nil)

// deleteWithProvenance routes a delete through the renter, carrying the content hash when the
// renter supports provenance so the reference guard runs. Without provenance (empty hash or a
// renter lacking the capability) the guard cannot resolve references and the delete proceeds
// unconditionally, matching the pre-guard behavior.
func deleteWithProvenance(ctx context.Context, renter core.RenterService, ownerUserID uint, protocolName string, objectKey string, contentHash mh.Multihash) error {
	if len(contentHash) > 0 {
		if d, ok := renter.(contentHashDeleter); ok {
			return d.DeleteObjectWithProvenance(ctx, ownerUserID, protocolName, objectKey, contentHash)
		}
	}
	if ownerUserID == 0 {
		return renter.DeleteObject(ctx, protocolName, objectKey)
	}
	return renter.DeleteObjectForUser(ctx, ownerUserID, protocolName, objectKey)
}

// countContentReferences counts live references to one piece of content under (protocol, hash):
// upload rows that are active or hold an active pin, plus the active pins on those uploads.
// Reference authority is the portal database alone: the pins and uploads tables, no counters and
// no schema changes. excludeUploadID omits one upload row (reclaim's own tombstone); zero omits
// nothing. The query form mirrors reclaim's pre-delete guard; reads are autocommit statements
// inside the caller's retryable component lock, not one snapshot.
func countContentReferences(tx *gorm.DB, protocol string, hash mh.Multihash, excludeUploadID uint) (int64, error) {
	uploads := tx.Model(&models.Upload{}).Unscoped().
		Where("protocol = ? AND hash = ? AND id <> ?", protocol, hash, excludeUploadID).
		Where("(deleted_at IS NULL OR EXISTS (SELECT 1 FROM pins p " +
			"WHERE p.upload_id = uploads.id AND p.deleted_at IS NULL))")
	var uploadRefs int64
	if err := uploads.Count(&uploadRefs).Error; err != nil {
		return 0, fmt.Errorf("counting content upload references: %w", err)
	}

	pins := tx.Model(&models.Pin{}).
		Joins("JOIN uploads u ON u.id = pins.upload_id").
		Where("u.protocol = ? AND u.hash = ? AND pins.upload_id <> ?", protocol, hash, excludeUploadID)
	var pinRefs int64
	if err := pins.Count(&pinRefs).Error; err != nil {
		return 0, fmt.Errorf("counting content pin references: %w", err)
	}
	return uploadRefs + pinRefs, nil
}
