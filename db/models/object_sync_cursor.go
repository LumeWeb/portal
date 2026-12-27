package models

import (
	"gorm.io/gorm"
)

func init() {
	registerModel(&ObjectSyncCursor{})
}

// ObjectSyncCursor stores the cursor position for the sealed-data refresh
// loop. There is always at most one row (singleton, keyed by the constant
// default key). The cursor tracks progress through the indexer's object
// event feed so that the loop can resume after restart.
type ObjectSyncCursor struct {
	gorm.Model
	// Cursor holds a JSON-encoded siastorage.EventCursor. Pre-fork rows stored
	// slabs.Cursor ({After,Key}); the ID component is lost on first read, so
	// same-timestamp events may replay; repeat writes are idempotent.
	Cursor string
}

func (ObjectSyncCursor) TableName() string { return "object_sync_cursor" }
