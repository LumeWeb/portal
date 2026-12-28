package indexd

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db"
	"go.lumeweb.com/portal/db/models"
	sdk "go.sia.tech/siastorage"
	"go.uber.org/zap"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// syncInterval is how often the sealed-data refresh loop runs.
const syncInterval = 24 * time.Hour

// syncBatchSize is the number of object events fetched per API call.
const syncBatchSize = 100

// SyncLoopCfg holds the dependencies for the sealed-data refresh loop.
type SyncLoopCfg struct {
	Component core.Component
	Logger    *core.Logger
	SDK       SDK
}

// SealedDataSyncLoop periodically fetches object events from the indexer and
// refreshes the sealed data stored in renter_objects rows. The indexer may
// re-balance slabs across hosts over time; the sealed data we store locally
// contains slab locations and encryption keys, so it must be refreshed to
// keep downloads working.
//
// This mirrors s3d's syncMetadataLoop pattern: fetch events via cursor
// pagination, re-seal each object (which picks up updated slab info), and
// update the local DB row. Deleted objects in the feed are skipped — the
// portal manages its own deletion lifecycle.
func SealedDataSyncLoop(ctx context.Context, cfg SyncLoopCfg, done chan struct{}) {
	defer close(done)

	// Sync once on startup.
	if err := syncSealedData(ctx, cfg); err != nil {
		cfg.Logger.Error("sealed-data sync failed", zap.Error(err))
	}

	t := time.NewTicker(syncInterval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := syncSealedData(ctx, cfg); err != nil {
				cfg.Logger.Error("sealed-data sync failed", zap.Error(err))
			}
		}
	}
}

// syncSealedData fetches object events from the indexer since the last sync
// and updates the sealed_data column in renter_objects for any objects whose
// sealed data has changed.
func syncSealedData(ctx context.Context, cfg SyncLoopCfg) error {
	cursor, err := getSyncCursor(cfg.Component)
	if err != nil {
		return fmt.Errorf("failed to get sync cursor: %w", err)
	}

	var synced int
	for ctx.Err() == nil {
		events, err := cfg.SDK.ObjectEvents(ctx, cursor, syncBatchSize)
		if err != nil {
			return fmt.Errorf("failed to fetch object events: %w", err)
		}
		if len(events) == 0 {
			break
		}

		failedIdx := -1
		for i, ev := range events {
			if ev.Deleted {
				// The portal manages its own deletion lifecycle. An object
				// deleted from the indexer may still have a local row if the
				// deletion was initiated by the portal. Skip — the local
				// deletion path handles cleanup.
				continue
			}
			if ev.Object == nil {
				continue
			}

			// Re-seal the object to pick up any updated slab info from the
			// indexer (e.g. re-balanced sectors, changed host set).
			sealed, err := cfg.SDK.SealObject(ev.Object)
			if err != nil {
				cfg.Logger.Error("failed to seal object during sync",
					zap.Stringer("objectID", ev.ID),
					zap.Error(err),
				)
				failedIdx = i
				break
			}
			sealedJSON, err := json.Marshal(sealed)
			if err != nil {
				cfg.Logger.Error("failed to marshal sealed object during sync",
					zap.Stringer("objectID", ev.ID),
					zap.Error(err),
				)
				failedIdx = i
				break
			}

			siaObjectID := ev.Object.ID().String()
			var rawID [32]byte
			n, err := hex.Decode(rawID[:], []byte(siaObjectID))
			if err != nil || n != 32 {
				cfg.Logger.Error("failed to parse sia_object_id during sync",
					zap.String("siaObjectID", siaObjectID),
					zap.Error(err),
				)
				failedIdx = i
				break
			}

			// Update the sealed_data for the matching renter_objects row.
			// Only update rows in "uploaded" state — staged/packing objects
			// haven't been sealed yet.
			var rowsAffected int64
			if err := db.RetryableComponentLock(cfg.Component, func(db *gorm.DB) *gorm.DB {
				result := db.WithContext(ctx).
					Model(&models.RenterObject{}).
					Where("sia_object_id = ? AND status = ?", siaObjectID, models.RenterObjectStatusUploaded).
					Update("sealed_data", datatypes.JSON(sealedJSON))
				rowsAffected = result.RowsAffected
				return result
			}); err != nil {
				cfg.Logger.Error("failed to update sealed_data during sync",
					zap.String("siaObjectID", siaObjectID),
					zap.Error(err),
				)
				failedIdx = i
				break
			}

			if rowsAffected > 0 {
				synced++
			}
		}

		// On a failed event, hold the cursor before it so the next pass
		// retries it. Otherwise the update is lost silently, and a
		// persistently failing event stalls the loop until it recovers.
		if failedIdx >= 0 {
			if failedIdx > 0 {
				cursor = events[failedIdx-1].Cursor()
				if err := setSyncCursor(cfg.Component, cursor); err != nil {
					return fmt.Errorf("failed to update sync cursor: %w", err)
				}
			}
			break
		}

		cursor = events[len(events)-1].Cursor()
		if err := setSyncCursor(cfg.Component, cursor); err != nil {
			return fmt.Errorf("failed to update sync cursor: %w", err)
		}
	}

	if synced > 0 {
		cfg.Logger.Info("synced sealed data from indexer", zap.Int("synced", synced))
	}
	return nil
}

// getSyncCursor reads the persisted cursor from the database. Returns a zero
// cursor (start of time) if no cursor has been stored yet.
func getSyncCursor(component core.Component) (sdk.EventCursor, error) {
	var record models.ObjectSyncCursor
	if err := db.RetryableComponentLock(component, func(db *gorm.DB) *gorm.DB {
		return db.First(&record)
	}); err != nil {
		if err == gorm.ErrRecordNotFound {
			return sdk.EventCursor{}, nil
		}
		return sdk.EventCursor{}, err
	}
	if record.Cursor == "" {
		return sdk.EventCursor{}, nil
	}
	var cursor sdk.EventCursor
	if err := json.Unmarshal([]byte(record.Cursor), &cursor); err != nil {
		return sdk.EventCursor{}, fmt.Errorf("failed to unmarshal cursor: %w", err)
	}
	return cursor, nil
}

// setSyncCursor persists the cursor to the database (upsert).
func setSyncCursor(component core.Component, cursor sdk.EventCursor) error {
	data, err := json.Marshal(cursor)
	if err != nil {
		return fmt.Errorf("failed to marshal cursor: %w", err)
	}
	cursorStr := string(data)
	return db.RetryableComponentLock(component, func(db *gorm.DB) *gorm.DB {
		// Upsert: if a row exists, update it; otherwise create it.
		var existing models.ObjectSyncCursor
		result := db.First(&existing)
		if result.Error == gorm.ErrRecordNotFound {
			return db.Create(&models.ObjectSyncCursor{Cursor: cursorStr})
		}
		return db.Model(&existing).Update("cursor", cursorStr)
	})
}
