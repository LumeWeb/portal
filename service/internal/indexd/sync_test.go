package indexd

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db/models"
	sdk "go.sia.tech/siastorage"
	"go.uber.org/zap"
	"gorm.io/datatypes"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// syncStubSDK serves a fixed event page once per syncSealedData pass.
type syncStubSDK struct {
	events        []sdk.ObjectEvent
	sealErrOnCall int // fail the Nth SealObject call; 0 never fails
	sealCalls     int
	calls         int
}

func (m *syncStubSDK) UploadPacked(ctx context.Context, opts ...sdk.UploadOption) (PackedUploader, error) {
	return nil, errors.New("unused")
}

func (m *syncStubSDK) Download(ctx context.Context, obj *sdk.Object, opts ...sdk.DownloadOption) (io.ReadCloser, error) {
	return nil, errors.New("unused")
}

func (m *syncStubSDK) PinObject(ctx context.Context, obj *sdk.Object) error {
	return nil
}

func (m *syncStubSDK) DeleteObject(ctx context.Context, key [32]byte) error {
	return nil
}

func (m *syncStubSDK) CreateSpace(ctx context.Context, name string, metadata []byte) ([32]byte, [32]byte, error) {
	return [32]byte{}, [32]byte{}, errors.New("unused")
}

func (m *syncStubSDK) SharedSpace(ctx context.Context, seed [32]byte) (SpaceHandle, error) {
	return nil, errors.New("unused")
}

func (m *syncStubSDK) SealObject(obj *sdk.Object) (sdk.SealedObject, error) {
	m.sealCalls++
	if m.sealErrOnCall > 0 && m.sealCalls == m.sealErrOnCall {
		return sdk.SealedObject{}, errors.New("seal boom")
	}
	return sdk.SealedObject{}, nil
}

func (m *syncStubSDK) UnsealObject(sealed sdk.SealedObject) (*sdk.Object, error) {
	return nil, errors.New("unused")
}

func (m *syncStubSDK) ObjectEvents(ctx context.Context, cursor sdk.EventCursor, limit int) ([]sdk.ObjectEvent, error) {
	m.calls++
	if m.calls > 1 {
		return nil, nil
	}
	return m.events, nil
}

// syncStubComponent backs the sync loop with a plain SQLite database.
type syncStubComponent struct {
	core.BaseComponent
}

func (c *syncStubComponent) ID() string { return "sync-stub" }

func newSyncTestEnv(t *testing.T) (*gorm.DB, *syncStubComponent) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "sync.db")), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gdb.AutoMigrate(&models.RenterObject{}, &models.ObjectSyncCursor{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := gdb.DB(); err == nil {
			sqlDB.Close()
		}
	})
	var comp syncStubComponent
	comp.SetDB(gdb)
	return gdb, &comp
}

func seedSyncRow(t *testing.T, gdb *gorm.DB, siaObjectID string) {
	t.Helper()
	row := models.RenterObject{
		Protocol:    "sia",
		ObjectKey:   "key-" + siaObjectID[:16],
		Size:        10,
		SiaObjectID: siaObjectID,
		Status:      models.RenterObjectStatusUploaded,
		SealedData:  datatypes.JSON(`{"old":true}`),
	}
	if err := gdb.Create(&row).Error; err != nil {
		t.Fatalf("seed renter_objects row: %v", err)
	}
}

// TestSyncSealedDataHoldsCursorBeforeFailedEvent covers a mid-batch seal
// failure: the cursor holds before the failed event, and a later pass with
// sealing working retries it and advances past it.
func TestSyncSealedDataHoldsCursorBeforeFailedEvent(t *testing.T) {
	gdb, comp := newSyncTestEnv(t)
	obj := sdk.NewEmptyObject()
	objID := obj.ID().String()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ev0 := sdk.ObjectEvent{ID: obj.ID(), UpdatedAt: base, Object: obj}
	ev1 := sdk.ObjectEvent{ID: obj.ID(), UpdatedAt: base.Add(time.Second), Object: obj}
	seedSyncRow(t, gdb, objID)

	cfg := SyncLoopCfg{Component: comp, Logger: core.NewLogger(nil, zap.NewNop()), SDK: &syncStubSDK{
		events:        []sdk.ObjectEvent{ev0, ev1},
		sealErrOnCall: 2,
	}}
	if err := syncSealedData(context.Background(), cfg); err != nil {
		t.Fatalf("first pass: %v", err)
	}

	cursor, err := getSyncCursor(comp)
	if err != nil {
		t.Fatalf("get cursor: %v", err)
	}
	if want := ev0.Cursor(); cursor.AfterID != want.AfterID || !cursor.After.Equal(want.After) {
		t.Fatalf("cursor = %+v, want held before failed event %+v", cursor, want)
	}

	var row models.RenterObject
	if err := gdb.Where("sia_object_id = ?", objID).First(&row).Error; err != nil {
		t.Fatalf("load row: %v", err)
	}
	if string(row.SealedData) == `{"old":true}` {
		t.Fatal("sealed_data not refreshed for the event before the failure")
	}

	stub := cfg.SDK.(*syncStubSDK)
	stub.sealErrOnCall = 0
	stub.calls = 0
	if err := syncSealedData(context.Background(), cfg); err != nil {
		t.Fatalf("retry pass: %v", err)
	}
	cursor, err = getSyncCursor(comp)
	if err != nil {
		t.Fatalf("get cursor after retry: %v", err)
	}
	if want := ev1.Cursor(); cursor.AfterID != want.AfterID || !cursor.After.Equal(want.After) {
		t.Fatalf("cursor after retry = %+v, want %+v", cursor, want)
	}
}

// TestSyncSealedDataKeepsCursorWhenFirstEventFails covers a failure at the
// head of the batch: nothing is persisted, so the same batch is refetched.
func TestSyncSealedDataKeepsCursorWhenFirstEventFails(t *testing.T) {
	gdb, comp := newSyncTestEnv(t)
	obj := sdk.NewEmptyObject()
	objID := obj.ID().String()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ev := sdk.ObjectEvent{ID: obj.ID(), UpdatedAt: base, Object: obj}
	seedSyncRow(t, gdb, objID)

	cfg := SyncLoopCfg{Component: comp, Logger: core.NewLogger(nil, zap.NewNop()), SDK: &syncStubSDK{
		events:        []sdk.ObjectEvent{ev},
		sealErrOnCall: 1,
	}}
	if err := syncSealedData(context.Background(), cfg); err != nil {
		t.Fatalf("sync pass: %v", err)
	}

	cursor, err := getSyncCursor(comp)
	if err != nil {
		t.Fatalf("get cursor: %v", err)
	}
	if !cursor.IsZero() {
		t.Fatalf("cursor should stay untouched, got %+v", cursor)
	}
	var row models.RenterObject
	if err := gdb.Where("sia_object_id = ?", objID).First(&row).Error; err != nil {
		t.Fatalf("load row: %v", err)
	}
	if string(row.SealedData) != `{"old":true}` {
		t.Fatalf("sealed_data should be untouched, got %s", row.SealedData)
	}
}
