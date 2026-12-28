package models

import (
	"reflect"
	"testing"
)

func TestRenterSpaceRegistered(t *testing.T) {
	for _, m := range GetModels() {
		if reflect.TypeOf(m) == reflect.TypeOf(&RenterSpace{}) {
			return
		}
	}
	t.Fatal("RenterSpace is not registered in GetModels()")
}

// TestRenterSpaceSyncCursorField proves the per-space event cursor position
// field exists on the model (persisted by the space sealed-data sync loop).
func TestRenterSpaceSyncCursorField(t *testing.T) {
	field, ok := reflect.TypeOf(RenterSpace{}).FieldByName("SyncCursor")
	if !ok {
		t.Fatal("RenterSpace must have a SyncCursor field for the per-space event cursor")
	}
	if field.Type.Kind() != reflect.String {
		t.Fatalf("SyncCursor must be a string holding JSON-encoded EventCursor, got %s", field.Type.Kind())
	}
}
