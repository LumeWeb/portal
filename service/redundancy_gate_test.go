package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"go.lumeweb.com/portal/config"
	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/service/internal/indexd"
	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"
)

// fakeFootprint supplies controlled sizes to the redundancy gate; the concrete
// *sdk.Object caches its sizes from the native handle and cannot be fabricated.
type fakeFootprint struct {
	size    uint64
	encoded uint64
}

func (f fakeFootprint) Size() uint64        { return f.size }
func (f fakeFootprint) EncodedSize() uint64 { return f.encoded }

// stubSealSDK answers only SealObject; the embedded interface panics on any other call.
type stubSealSDK struct {
	indexd.SDK
}

func (s *stubSealSDK) SealObject(_ *sdk.Object) (sdk.SealedObject, error) {
	return sdk.SealedObject{}, nil
}

// newRedundancyRenter wires a RenterService over an in-memory DB and a stubbed
// config manager carrying the given sia shard counts.
func newRedundancyRenter(t *testing.T, dataShards, parityShards uint8) (*RenterService, *gorm.DB) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, gdb.AutoMigrate(&models.RenterObject{}))

	cfgMgr := config.NewMockManager(t)
	cfgMgr.On("Config").Return(&config.Config{
		Core: config.CoreConfig{
			Storage: config.StorageConfig{
				Sia: config.SiaConfig{DataShards: dataShards, ParityShards: parityShards},
			},
		},
	})

	r := &RenterService{BaseComponent: &core.BaseComponent{}}
	r.SetConfig(cfgMgr)
	r.SetLogger(core.NewLogger(nil, zap.NewNop()))
	r.SetDB(gdb)
	r.SetSDK(&stubSealSDK{})
	return r, gdb
}

func TestCheckRedundancy_InsufficientFootprintFails(t *testing.T) {
	r, _ := newRedundancyRenter(t, 10, 20)
	err := r.checkRedundancy([]core.SealedFootprint{fakeFootprint{size: 120 * 4096, encoded: 240 * 4096}})
	require.Error(t, err)
	assert.True(t, errors.Is(err, core.ErrInsufficientRedundancy))
	assert.True(t, core.IsRenterErrorType(err, core.ErrKeyInsufficientRedundancy))
}

func TestCheckRedundancy_CompliantRatioPasses(t *testing.T) {
	r, _ := newRedundancyRenter(t, 10, 20)
	require.NoError(t, r.checkRedundancy([]core.SealedFootprint{fakeFootprint{size: 100, encoded: 300}}))
}

func TestCheckRedundancy_BoundaryAtConfiguredRatio(t *testing.T) {
	r, _ := newRedundancyRenter(t, 10, 20)
	require.Error(t, r.checkRedundancy([]core.SealedFootprint{fakeFootprint{size: 100, encoded: 299}}))
	require.NoError(t, r.checkRedundancy([]core.SealedFootprint{fakeFootprint{size: 100, encoded: 300}}))
}

func TestCheckRedundancy_MultiObjectBatchFailsOnOneMiss(t *testing.T) {
	r, _ := newRedundancyRenter(t, 10, 20)
	objs := []core.SealedFootprint{
		fakeFootprint{size: 100, encoded: 300},
		fakeFootprint{size: 100, encoded: 200},
		fakeFootprint{size: 100, encoded: 300},
	}
	err := r.checkRedundancy(objs)
	require.Error(t, err)
	assert.True(t, errors.Is(err, core.ErrInsufficientRedundancy))
}

func TestCheckRedundancy_SentinelDistinctFromNotImportable(t *testing.T) {
	r, _ := newRedundancyRenter(t, 10, 20)
	err := r.checkRedundancy([]core.SealedFootprint{fakeFootprint{size: 100, encoded: 100}})
	require.Error(t, err)

	// The old sentinel has no errors.New variable; compare against an instance of it.
	notImportable := core.NewRenterError(core.ErrKeyRenterObjectNotImportable, errors.New("no sealed record"))
	assert.False(t, errors.Is(err, notImportable))
	assert.False(t, core.IsRenterErrorType(err, core.ErrKeyRenterObjectNotImportable))
	assert.False(t, errors.Is(notImportable, core.ErrInsufficientRedundancy))
	assert.False(t, core.IsRenterErrorType(notImportable, core.ErrKeyInsufficientRedundancy))
}

func TestCheckRedundancy_ZeroSizeObjectSkips(t *testing.T) {
	r, _ := newRedundancyRenter(t, 10, 20)
	require.NoError(t, r.checkRedundancy([]core.SealedFootprint{fakeFootprint{}}))
}

func TestCheckRedundancy_UnconfiguredShardsSkip(t *testing.T) {
	r, _ := newRedundancyRenter(t, 0, 0)
	require.NoError(t, r.checkRedundancy([]core.SealedFootprint{fakeFootprint{size: 100, encoded: 100}}))
}

func TestPinAndStoreVia_RedundancyMissCleansUpAndWritesNoRow(t *testing.T) {
	r, gdb := newRedundancyRenter(t, 10, 20)
	orig := r.objectFootprint
	r.objectFootprint = func(*sdk.Object) core.SealedFootprint { return fakeFootprint{size: 100, encoded: 299} }
	t.Cleanup(func() { r.objectFootprint = orig })

	obj := sdk.NewEmptyObject()
	var cleaned []types.Hash256
	pinned := false
	err := r.pinAndStoreVia(context.Background(), obj, "sia", "gate-miss.dat", []byte("hash"), 100,
		func(_ context.Context, _ *sdk.Object) error { pinned = true; return nil },
		func(_ context.Context, id types.Hash256) error { cleaned = append(cleaned, id); return nil })

	require.Error(t, err)
	assert.True(t, errors.Is(err, core.ErrInsufficientRedundancy))
	assert.True(t, core.IsRenterErrorType(err, core.ErrKeyInsufficientRedundancy))
	assert.True(t, pinned, "the gate runs only after pin and seal succeed")
	assert.Equal(t, []types.Hash256{obj.ID()}, cleaned)

	var count int64
	require.NoError(t, gdb.Model(&models.RenterObject{}).Count(&count).Error)
	assert.Zero(t, count, "a redundancy miss must not persist a renter_objects row")
}

func TestPinAndStoreVia_CompliantFootprintPersistsRow(t *testing.T) {
	r, gdb := newRedundancyRenter(t, 10, 20)
	orig := r.objectFootprint
	r.objectFootprint = func(*sdk.Object) core.SealedFootprint { return fakeFootprint{size: 100, encoded: 300} }
	t.Cleanup(func() { r.objectFootprint = orig })

	obj := sdk.NewEmptyObject()
	err := r.pinAndStoreVia(context.Background(), obj, "sia", "gate-ok.dat", []byte("hash"), 100,
		func(_ context.Context, _ *sdk.Object) error { return nil },
		func(_ context.Context, _ types.Hash256) error { return nil })
	require.NoError(t, err)

	var rows []models.RenterObject
	require.NoError(t, gdb.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, obj.ID().String(), rows[0].SiaObjectID)
	assert.Equal(t, models.RenterObjectStatusUploaded, rows[0].Status)
}
