package event

import (
	"context"

	mh "github.com/multiformats/go-multihash"

	"go.lumeweb.com/portal/core"
)

const EVENT_UPLOAD_RECLAIMED = "upload.reclaimed"

// UploadReclaimedEvent is fired after an upload has been reclaimed: its last pin was removed
// and the record soft-deleted; backing-artifact reclaim runs post-commit on a best-effort
// basis. Plugins can listen to this signal to react to storage reclaim.
type UploadReclaimedEvent struct {
	Ctx      context.Context
	UploadID uint
	Protocol string
	Hash     mh.Multihash
}

func NewUploadReclaimedEvent(eventCtx context.Context, uploadID uint, protocol string, hash mh.Multihash) *UploadReclaimedEvent {
	return &UploadReclaimedEvent{
		Ctx:      eventCtx,
		UploadID: uploadID,
		Protocol: protocol,
		Hash:     hash,
	}
}

// OnUploadReclaimed registers a handler to run when an upload is reclaimed.
// This is a convenience wrapper around Listen for the EVENT_UPLOAD_RECLAIMED event.
func OnUploadReclaimed(ctx core.Context, handler func(context.Context, *UploadReclaimedEvent) error, priority ...int) {
	core.Listen[UploadReclaimedEvent](ctx, EVENT_UPLOAD_RECLAIMED, func(e *core.CoreEvent[UploadReclaimedEvent]) error {
		event := e.Data
		return handler(e.Data.Ctx, &event)
	}, priority...)
}
