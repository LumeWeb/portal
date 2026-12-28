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

// SpaceSyncLoopCfg holds the dependencies for the per-space sealed-data refresh loop; its
// cadence and page size match the account loop because the convergence need is identical.
type SpaceSyncLoopCfg struct {
	Component core.Component
	Logger    *core.Logger
	SDK       SDK
}

// SpaceSealedDataSyncLoop refreshes each renter_spaces row's objects through that space's own
// indexer feed. After migrate-all uploads pin only into spaces and the account feed cannot see
// those events, so renter_objects.sealed_data would otherwise go stale for new uploads.
func SpaceSealedDataSyncLoop(ctx context.Context, cfg SpaceSyncLoopCfg, done chan struct{}) {
	defer close(done)

	// Sync once on startup.
	if err := SyncSpaceSealedData(ctx, cfg); err != nil {
		cfg.Logger.Error("space sealed-data sync failed", zap.Error(err))
	}

	t := time.NewTicker(syncInterval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := SyncSpaceSealedData(ctx, cfg); err != nil {
				cfg.Logger.Error("space sealed-data sync failed", zap.Error(err))
			}
		}
	}
}

// SyncSpaceSealedData runs one pass over every renter_spaces row, syncing each space's feed into
// renter_objects.sealed_data. A failing space is logged and skipped, so the pass fails only on
// structural errors such as enumerating the registry.
func SyncSpaceSealedData(ctx context.Context, cfg SpaceSyncLoopCfg) error {
	var spaces []models.RenterSpace
	if err := db.RetryableComponentLock(cfg.Component, func(db *gorm.DB) *gorm.DB {
		return db.WithContext(ctx).Find(&spaces)
	}); err != nil {
		return fmt.Errorf("failed to load space registry: %w", err)
	}

	for i := range spaces {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := syncSpaceSealedData(ctx, cfg, &spaces[i]); err != nil {
			cfg.Logger.Error("space sealed-data sync failed for space; skipped",
				zap.Uint("spaceID", spaces[i].ID),
				zap.Uint("userID", spaces[i].UserID),
				zap.String("protocol", spaces[i].Protocol),
				zap.Error(err),
			)
			continue
		}
	}
	return nil
}

// syncSpaceSealedData fetches one space's indexer feed since that space's persisted cursor and
// updates renter_objects.sealed_data for objects whose sealed data changed. An empty cursor means
// the feed start, like the account cursor.
func syncSpaceSealedData(ctx context.Context, cfg SpaceSyncLoopCfg, space *models.RenterSpace) error {
	seed, err := decodeSpaceSeedHex(space.SpaceKeySeed)
	if err != nil {
		return err
	}
	handle, err := cfg.SDK.SharedSpace(ctx, seed)
	if err != nil {
		return fmt.Errorf("failed to open space handle: %w", err)
	}

	cursor, err := getSpaceSyncCursor(space.SyncCursor)
	if err != nil {
		cfg.Logger.Warn("discarding unparseable space sync cursor",
			zap.Uint("spaceID", space.ID),
			zap.Error(err),
		)
		if clearErr := clearSpaceSyncCursor(cfg.Component, space.ID); clearErr != nil {
			return fmt.Errorf("failed to clear space sync cursor: %w", clearErr)
		}
		space.SyncCursor = ""
		cursor = sdk.EventCursor{}
	}

	var synced int
	firstAttempt := true
	for ctx.Err() == nil {
		events, err := handle.ObjectEvents(ctx, cursor, syncBatchSize)
		if err != nil {
			// A cursor the feed no longer recognises would fail every later pass. Retry from the
			// start only while nothing has been read: clearing here would throw away positions the
			// pages already persisted and cost a full rescan on a transient failure.
			if firstAttempt {
				firstAttempt = false
				cfg.Logger.Warn("space feed rejected the stored cursor, restarting from feed start",
					zap.Uint("spaceID", space.ID),
					zap.Error(err),
				)
				cursor = sdk.EventCursor{}
				continue
			}
			return fmt.Errorf("failed to fetch space object events: %w", err)
		}
		firstAttempt = false
		if len(events) == 0 {
			break
		}

		failedIdx := -1
		for i, ev := range events {
			if ev.Deleted {
				// Same policy as the account loop: the portal manages its own
				// deletion lifecycle. Skip — the local deletion path handles
				// cleanup.
				continue
			}
			if ev.Object == nil {
				continue
			}

			// Re-seal with the app-key SDK: both download paths unseal renter_objects.sealed_data with
			// the account SDK before serving, whether bytes come from the space handle or the account
			// fallback (see RenterService.GetObject).
			sealed, err := cfg.SDK.SealObject(ev.Object)
			if err != nil {
				cfg.Logger.Error("failed to seal object during space sync",
					zap.Uint("spaceID", space.ID),
					zap.Stringer("objectID", ev.ID),
					zap.Error(err),
				)
				failedIdx = i
				break
			}
			sealedJSON, err := json.Marshal(sealed)
			if err != nil {
				cfg.Logger.Error("failed to marshal sealed object during space sync",
					zap.Uint("spaceID", space.ID),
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
				cfg.Logger.Error("failed to parse sia_object_id during space sync",
					zap.Uint("spaceID", space.ID),
					zap.String("siaObjectID", siaObjectID),
					zap.Error(err),
				)
				failedIdx = i
				break
			}

			// Only "uploaded" rows are sealed yet, matching the account loop's predicate. Migrated objects
			// sit in both feeds, so the account loop may write this row too; both store the same canonical
			// app-key seal and one UPDATE replaces the whole column, so last-writer-wins converges.
			var rowsAffected int64
			if err := db.RetryableComponentLock(cfg.Component, func(db *gorm.DB) *gorm.DB {
				result := db.WithContext(ctx).
					Model(&models.RenterObject{}).
					Where("sia_object_id = ? AND status = ?", siaObjectID, models.RenterObjectStatusUploaded).
					Update("sealed_data", datatypes.JSON(sealedJSON))
				rowsAffected = result.RowsAffected
				return result
			}); err != nil {
				cfg.Logger.Error("failed to update sealed_data during space sync",
					zap.Uint("spaceID", space.ID),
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

		// Hold the cursor before a failed event so the next pass retries it. Advancing past the failure
		// would leave that row's sealed_data stale until a new event arrives for it.
		if failedIdx >= 0 {
			if failedIdx > 0 {
				cursor = events[failedIdx-1].Cursor()
				if err := setSpaceSyncCursor(cfg.Component, space.ID, cursor); err != nil {
					return fmt.Errorf("failed to update space sync cursor: %w", err)
				}
			}
			break
		}

		last := events[len(events)-1]
		cursor = last.Cursor()
		if err := setSpaceSyncCursor(cfg.Component, space.ID, cursor); err != nil {
			return fmt.Errorf("failed to update space sync cursor: %w", err)
		}
	}

	if synced > 0 {
		cfg.Logger.Info("synced sealed data from space feed",
			zap.Uint("spaceID", space.ID),
			zap.Int("synced", synced),
		)
	}
	return nil
}

// decodeSpaceSeedHex hex-decodes a registry seed into the 32 bytes the fork's
// SpaceKey takes. Mirrors RenterService.decodeSpaceSeed (kept here so the loop
// does not depend on the service package).
func decodeSpaceSeedHex(seedHex string) ([32]byte, error) {
	var seed [32]byte
	raw, err := hex.DecodeString(seedHex)
	if err != nil {
		return seed, fmt.Errorf("invalid space key seed in registry: %w", err)
	}
	if len(raw) != 32 {
		return seed, fmt.Errorf("space key seed must be 32 bytes, got %d", len(raw))
	}
	copy(seed[:], raw)
	return seed, nil
}

// getSpaceSyncCursor decodes a persisted per-space cursor. Empty (never
// written) means the feed start — the zero cursor.
func getSpaceSyncCursor(stored string) (sdk.EventCursor, error) {
	if stored == "" {
		return sdk.EventCursor{}, nil
	}
	var cursor sdk.EventCursor
	if err := json.Unmarshal([]byte(stored), &cursor); err != nil {
		return sdk.EventCursor{}, fmt.Errorf("failed to unmarshal cursor: %w", err)
	}
	return cursor, nil
}

// clearSpaceSyncCursor drops a space's persisted cursor so the next pass reads from feed start.
// Replaying a feed is safe because re-sealing an object is deterministic and its record update is
// idempotent, which makes recovery cheaper than leaving the space stuck behind one bad position.
func clearSpaceSyncCursor(component core.Component, spaceID uint) error {
	return db.RetryableComponentLock(component, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&models.RenterSpace{}).Where("id = ?", spaceID).
			Update("sync_cursor", "")
	})
}

// setSpaceSyncCursor persists a per-space cursor onto its registry row.
func setSpaceSyncCursor(component core.Component, spaceID uint, cursor sdk.EventCursor) error {
	data, err := json.Marshal(cursor)
	if err != nil {
		return fmt.Errorf("failed to marshal cursor: %w", err)
	}
	cursorStr := string(data)
	return db.RetryableComponentLock(component, func(db *gorm.DB) *gorm.DB {
		return db.Model(&models.RenterSpace{}).Where("id = ?", spaceID).
			Update("sync_cursor", cursorStr)
	})
}
