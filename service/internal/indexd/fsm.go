package indexd

import (
	"context"
	"fmt"

	"github.com/samber/lo"
	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db"
	"go.lumeweb.com/portal/db/models"
	"go.opentelemetry.io/otel/attribute"
	"gorm.io/gorm"
)

// siaObjectStateTransitions is the single source of truth for RenterObject status
// legality: each destination lists the only source states a transition may come from.
var siaObjectStateTransitions = map[models.RenterObjectStatus][]string{
	models.RenterObjectStatusPacking: {
		string(models.RenterObjectStatusStaged),
	},
	models.RenterObjectStatusUploaded: {
		string(models.RenterObjectStatusPacking),
	},
	models.RenterObjectStatusDeleting: {
		string(models.RenterObjectStatusStaged),
		string(models.RenterObjectStatusUploaded),
	},
	models.RenterObjectStatusStaged: {
		string(models.RenterObjectStatusPacking),
	},
}

// CanTransition reports whether current is a legal source state for newState.
// Legality lives in siaObjectStateTransitions; the conditional UPDATE in
// TransitionState is what enforces it under concurrency.
func CanTransition(current, newState models.RenterObjectStatus) bool {
	return lo.Contains(siaObjectStateTransitions[newState], string(current))
}

// TransitionState performs a CAS state transition on the RenterObject with the
// given ID. It first validates the transition against siaObjectStateTransitions,
// then issues a conditional UPDATE that only succeeds if the current DB status
// matches the expected current state.
//
// Returns:
// - rowsAffected == 0, nil: object was modified by another goroutine (race)
// - rowsAffected == 1, nil: transition succeeded
// - 0, error: database error or invalid transition
func TransitionState(component core.Component, ctx context.Context, id uint, current, newState models.RenterObjectStatus) (int64, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.TransitionState")
	defer span.End()
	span.SetAttributes(
		attribute.Int64("indexd.objectId", int64(id)),
		attribute.String("indexd.currentState", string(current)),
		attribute.String("indexd.newState", string(newState)),
	)
	if !CanTransition(current, newState) {
		return 0, fmt.Errorf("invalid transition: %s -> %s", current, newState)
	}

	var rowsAffected int64
	if err := db.RetryableComponentTransaction(component, ctx, func(tx *gorm.DB) *gorm.DB {
		result := tx.Model(&models.RenterObject{}).
			Where("id = ? AND status = ?", id, current).
			Update("status", newState)
		rowsAffected = result.RowsAffected
		return result
	}); err != nil {
		return 0, fmt.Errorf("failed to CAS %s->%s: %w", current, newState, err)
	}

	return rowsAffected, nil
}

// TransitionStateWithUpdates performs a CAS state transition and applies
// additional column updates in the same transaction. Used when transitioning
// to "uploaded" and needing to set sia_object_id, sealed_data, and clear
// staging_key atomically with the status change.
func TransitionStateWithUpdates(component core.Component, ctx context.Context, id uint, current, newState models.RenterObjectStatus, updates map[string]interface{}) (int64, error) {
	ctx, span := core.TraceMethod(ctx, "indexd.TransitionStateWithUpdates")
	defer span.End()
	span.SetAttributes(
		attribute.Int64("indexd.objectId", int64(id)),
		attribute.String("indexd.currentState", string(current)),
		attribute.String("indexd.newState", string(newState)),
		attribute.Int("indexd.updateFieldCount", len(updates)),
	)
	if !CanTransition(current, newState) {
		return 0, fmt.Errorf("invalid transition: %s -> %s", current, newState)
	}

	// Merge the status into the updates map.
	if updates == nil {
		updates = map[string]interface{}{}
	}
	updates["status"] = newState

	var rowsAffected int64
	if err := db.RetryableComponentTransaction(component, ctx, func(tx *gorm.DB) *gorm.DB {
		result := tx.Model(&models.RenterObject{}).
			Where("id = ? AND status = ?", id, current).
			Updates(updates)
		rowsAffected = result.RowsAffected
		return result
	}); err != nil {
		return 0, fmt.Errorf("failed to CAS %s->%s with updates: %w", current, newState, err)
	}

	return rowsAffected, nil
}
