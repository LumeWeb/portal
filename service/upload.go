package service

import (
	"context"
	"errors"
	"fmt"

	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db"
	"go.lumeweb.com/portal/db/models"
	uploadMetrics "go.lumeweb.com/portal/service/internal/upload"
	"gorm.io/gorm"
)

var _ core.UploadService = (*UploadServiceDefault)(nil)

func init() {
	core.RegisterService(core.ServiceInfo{
		ID:      core.UPLOAD_SERVICE,
		Factory: NewMetadataService,
		Metrics: uploadMetrics.GetCollectors(),
	})
}

type UploadServiceDefault struct {
	*core.BaseComponent
}

func NewMetadataService() (core.Service, []core.ContextBuilderOption, error) {
	meta := &UploadServiceDefault{}

	return meta, nil, nil
}

func (m *UploadServiceDefault) ID() string {
	return core.UPLOAD_SERVICE
}

func (m *UploadServiceDefault) SaveUpload(ctx context.Context, upload *models.Upload) error {
	ctx, span := core.TraceMethod(ctx, "UploadServiceDefault.SaveUpload")
	defer span.End()

	return core.MetricTrack(
		uploadMetrics.UploadDuration.WithLabelValues(uploadMetrics.LabelOpSave),
		uploadMetrics.UploadFailed.WithLabelValues(uploadMetrics.LabelOpSave),
		func() error {
			created := false
			err := db.RetryableComponentTransaction(m, ctx, func(tx *gorm.DB) *gorm.DB {
				existingUpload := &models.Upload{
					Hash:     upload.Hash,
					Protocol: upload.Protocol,
				}

				err := db.RetryOnLock(tx, func(db *gorm.DB) *gorm.DB {
					return db.Model(existingUpload).Where(existingUpload).First(existingUpload)
				})

				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					_ = tx.AddError(err)
					return tx
				}

				// If the record doesn't exist, create a new one
				if errors.Is(err, gorm.ErrRecordNotFound) {
					created = true
					return tx.Create(upload)
				}

				// Write-once provenance: on a (hash, protocol) match never overwrite UserID,
				// UploaderIP or Size; fill MimeType only when empty. Provenance remains
				// answerable via models.Request + the usage-event ledger.
				if existingUpload.MimeType == "" && upload.MimeType != "" {
					existingUpload.MimeType = upload.MimeType
				}

				save := tx.Save(existingUpload)

				if err = save.Error; err == nil {
					upload.ID = existingUpload.ID
				}

				return save
			})

			if err != nil {
				if !created {
					return err
				}

				// Race recovery for the create path only (no driver error codes): the unique
				// index rejects a concurrent loser's insert; if the row exists now, return
				// its ID with success. Other failures propagate untouched.
				var winner models.Upload
				lookupErr := db.RetryableComponentTransaction(m, ctx, func(tx *gorm.DB) *gorm.DB {
					return tx.Model(&models.Upload{}).
						Where(&models.Upload{Hash: upload.Hash, Protocol: upload.Protocol}).
						First(&winner)
				})
				if lookupErr == nil {
					upload.ID = winner.ID
					return nil
				}
				return err
			}

			uploadMetrics.UploadsSaved.WithLabelValues(uploadMetrics.LabelOpSave).Inc()
			return err
		},
	)
}

func (m *UploadServiceDefault) GetUpload(ctx context.Context, protocol string, objectHash core.StorageHash) (*models.Upload, error) {
	ctx, span := core.TraceMethod(ctx, "UploadServiceDefault.GetUpload")
	defer span.End()

	var upload models.Upload
	upload.Hash = objectHash.Multihash()
	upload.Protocol = protocol

	if upload.Hash == nil || len(upload.Hash) == 0 {
		return nil, gorm.ErrRecordNotFound
	}

	result, err := core.MetricTrackResult(
		uploadMetrics.UploadDuration.WithLabelValues(uploadMetrics.LabelOpGet),
		uploadMetrics.UploadFailed.WithLabelValues(uploadMetrics.LabelOpGet),
		func() (*models.Upload, error) {
			if err := db.RetryableComponentTransaction(m, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Model(&upload).Where(&upload).First(&upload)
			}); err != nil {
				return nil, err
			}
			return &upload, nil
		},
	)

	if err == nil {
		uploadMetrics.UploadsQueried.WithLabelValues(uploadMetrics.LabelOpGet).Inc()
	}
	return result, err
}

func (m *UploadServiceDefault) DeleteUpload(ctx context.Context, protocol string, objectHash core.StorageHash) error {
	ctx, span := core.TraceMethod(ctx, "UploadServiceDefault.DeleteUpload")
	defer span.End()

	var upload models.Upload
	upload.Hash = objectHash.Multihash()
	upload.Protocol = protocol

	if upload.Hash == nil || len(upload.Hash) == 0 {
		return gorm.ErrRecordNotFound
	}

	return core.MetricTrack(
		uploadMetrics.UploadDuration.WithLabelValues(uploadMetrics.LabelOpDelete),
		uploadMetrics.UploadFailed.WithLabelValues(uploadMetrics.LabelOpDelete),
		func() error {
			// Count remaining pins and tombstone the upload in one transaction so the
			// reference check and the delete are atomic. The count answers the same
			// question as the canonical pin helpers (active pins only, GORM default
			// scope; see PinServiceDefault.GetAllPinsByHash). Upload rows are tombstoned
			// (soft-deleted) only, never hard-deleted portal-side.
			var stillReferenced bool
			if err := db.RetryableComponentTransaction(m, ctx, func(tx *gorm.DB) *gorm.DB {
				if err := tx.Model(&models.Upload{}).Where(&upload).First(&upload).Error; err != nil {
					_ = tx.AddError(err)
					return tx
				}

				var pinCount int64
				if err := tx.Model(&models.Pin{}).Where("upload_id = ?", upload.ID).Count(&pinCount).Error; err != nil {
					_ = tx.AddError(err)
					return tx
				}

				if pinCount > 0 {
					// Refuse the delete; surface the typed error after the transaction.
					stillReferenced = true
					return tx
				}

				return tx.Delete(&upload)
			}); err != nil {
				return err
			}

			if stillReferenced {
				return core.NewAccountError(core.ErrKeyUploadStillReferenced, nil)
			}

			uploadMetrics.UploadsDeleted.WithLabelValues(uploadMetrics.LabelOpDelete).Inc()
			return nil
		},
	)
}

func (m *UploadServiceDefault) GetAllUploads(ctx context.Context) ([]*models.Upload, error) {
	ctx, span := core.TraceMethod(ctx, "UploadServiceDefault.GetAllUploads")
	defer span.End()

	result, err := core.MetricTrackResult(
		uploadMetrics.UploadDuration.WithLabelValues(uploadMetrics.LabelOpListAll),
		uploadMetrics.UploadFailed.WithLabelValues(uploadMetrics.LabelOpListAll),
		func() ([]*models.Upload, error) {
			var uploads []*models.Upload

			if err := db.RetryableComponentTransaction(m, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Find(&uploads)
			}); err != nil {
				return nil, err
			}

			return uploads, nil
		},
	)

	if err == nil {
		uploadMetrics.UploadsListed.WithLabelValues(uploadMetrics.LabelOpListAll).Inc()
	}
	return result, err
}

func (m *UploadServiceDefault) GetUploadByID(ctx context.Context, uploadID uint) (*models.Upload, error) {
	ctx, span := core.TraceMethod(ctx, "UploadServiceDefault.GetUploadByID")
	defer span.End()

	var upload models.Upload
	upload.ID = uploadID

	result, err := core.MetricTrackResult(
		uploadMetrics.UploadDuration.WithLabelValues(uploadMetrics.LabelOpGetByID),
		uploadMetrics.UploadFailed.WithLabelValues(uploadMetrics.LabelOpGetByID),
		func() (*models.Upload, error) {
			if err := db.RetryableComponentTransaction(m, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Model(&models.Upload{}).Where(&upload).First(&upload)
			}); err != nil {
				return nil, err
			}
			return &upload, nil
		},
	)

	if err == nil {
		uploadMetrics.UploadsQueried.WithLabelValues(uploadMetrics.LabelOpGetByID).Inc()
	}
	return result, err
}

func (m *UploadServiceDefault) GetUploadStats(ctx context.Context) ([]core.ProtocolUploadStat, error) {
	ctx, span := core.TraceMethod(ctx, "UploadServiceDefault.GetUploadStats")
	defer span.End()

	var stats []core.ProtocolUploadStat

	if err := db.RetryableComponentTransaction(m, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Table("uploads").
			Select("protocol, COUNT(DISTINCT id) as total_uploads, COALESCE(SUM(size), 0) as total_storage_bytes").
			Where("deleted_at IS NULL").
			Group("protocol").
			Scan(&stats)
	}); err != nil {
		return nil, fmt.Errorf("failed to get upload stats: %w", err)
	}

	return stats, nil
}
