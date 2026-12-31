package indexd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdk "go.sia.tech/siastorage"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"go.lumeweb.com/portal/config"
	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db/models"
)

// fakeGateFootprint supplies controlled sizes to the packing redundancy gate. Concrete
// *sdk.Object sizes come from native handles and cannot be fabricated.
type fakeGateFootprint struct {
	size    uint64
	encoded uint64
}

func (f fakeGateFootprint) Size() uint64        { return f.size }
func (f fakeGateFootprint) EncodedSize() uint64 { return f.encoded }

// gateTestComponent is the minimal core.Component the packing loop needs: a
// database for CAS transitions and a config manager for the shard threshold.
type gateTestComponent struct {
	*core.BaseComponent
}

func (c *gateTestComponent) ID() string { return "indexd-redundancy-gate-test" }

// gateSDK completes mockSDK with the space methods so it satisfies indexd.SDK.
type gateSDK struct {
	*mockSDK
}

func (g *gateSDK) CreateSpace(_ context.Context, _ string, _ []byte) ([32]byte, [32]byte, error) {
	return [32]byte{}, [32]byte{}, errors.New("not implemented")
}

func (g *gateSDK) SharedSpace(_ context.Context, _ [32]byte) (SpaceHandle, error) {
	return nil, errors.New("not implemented")
}

// newPackingGateFixture wires a PackingLoopCfg over a fresh in-memory database
// and a mock config manager carrying the given sia shard counts.
func newPackingGateFixture(t *testing.T, dataShards, parityShards uint8) (PackingLoopCfg, *gorm.DB, *gateSDK) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, gdb.AutoMigrate(&models.RenterObject{}))

	sdkMock := &gateSDK{mockSDK: &mockSDK{upload: newMockPackedUpload(nil, -1)}}

	component := &gateTestComponent{BaseComponent: &core.BaseComponent{}}
	component.SetDB(gdb)

	cfgMgr := config.NewMockManager(t)
	cfgMgr.On("Config").Return(&config.Config{
		Core: config.CoreConfig{
			Storage: config.StorageConfig{
				Sia: config.SiaConfig{DataShards: dataShards, ParityShards: parityShards},
			},
		},
	})
	component.SetConfig(cfgMgr)

	cfg := PackingLoopCfg{
		Component:      component,
		Logger:         core.NewLogger(nil, zap.NewNop()),
		SDK:            sdkMock,
		StagingBackend: NewMemoryStagingBackend(),
		SlabSize:       1024,
	}
	return cfg, gdb, sdkMock
}

// seedStagedObject stages data and persists a staged renter_objects row.
func seedStagedObject(t *testing.T, gdb *gorm.DB, cfg PackingLoopCfg, objectKey string, data []byte) models.RenterObject {
	t.Helper()
	stagingKey, err := cfg.StagingBackend.Put(context.Background(), bytes.NewReader(data))
	require.NoError(t, err)
	obj := models.RenterObject{
		Protocol:   "sia",
		Bucket:     "sia",
		ObjectKey:  objectKey,
		StagingKey: stagingKey,
		Size:       int64(len(data)),
		Status:     models.RenterObjectStatusStaged,
	}
	require.NoError(t, gdb.Create(&obj).Error)
	return obj
}

func findRow(t *testing.T, gdb *gorm.DB, objectKey string) models.RenterObject {
	t.Helper()
	var row models.RenterObject
	require.NoError(t, gdb.Where("object_key = ?", objectKey).First(&row).Error)
	return row
}

func TestPackStagedObjects_RedundancyMiss_RevertsAndDeletesOrphan(t *testing.T) {
	cfg, gdb, sdkMock := newPackingGateFixture(t, 10, 20)
	obj := sdk.NewEmptyObject()
	sdkMock.upload.finalizeVals = []*sdk.Object{obj}
	cfg.ObjectFootprint = func(*sdk.Object) core.SealedFootprint {
		return fakeGateFootprint{size: 100, encoded: 299}
	}

	seedStagedObject(t, gdb, cfg, "gate-miss.dat", []byte("payload"))

	require.NoError(t, PackStagedObjects(context.Background(), cfg))

	row := findRow(t, gdb, "gate-miss.dat")
	assert.Equal(t, models.RenterObjectStatusStaged, row.Status,
		"a redundancy miss must revert the row to staged, never upload it")
	assert.Empty(t, row.SiaObjectID, "a missed object must not be recorded as uploaded")
	assert.Contains(t, sdkMock.deletedObjs, obj.ID(),
		"the orphaned SDK object must be deleted after a redundancy miss")
}

func TestPackStagedObjects_RedundancyCompliant_TransitionsToUploaded(t *testing.T) {
	cfg, gdb, sdkMock := newPackingGateFixture(t, 10, 20)
	obj := sdk.NewEmptyObject()
	sdkMock.upload.finalizeVals = []*sdk.Object{obj}
	cfg.ObjectFootprint = func(*sdk.Object) core.SealedFootprint {
		return fakeGateFootprint{size: 100, encoded: 300}
	}

	staged := seedStagedObject(t, gdb, cfg, "gate-ok.dat", []byte("payload"))

	require.NoError(t, PackStagedObjects(context.Background(), cfg))

	row := findRow(t, gdb, "gate-ok.dat")
	assert.Equal(t, models.RenterObjectStatusUploaded, row.Status,
		"a compliant footprint must proceed through the packing->uploaded transition")
	assert.Equal(t, obj.ID().String(), row.SiaObjectID)
	assert.Empty(t, row.StagingKey, "the staging key must be cleared on upload")
	assert.NotContains(t, sdkMock.deletedObjs, obj.ID(),
		"the compliant path must not delete the SDK object")

	_, err := cfg.StagingBackend.Size(context.Background(), staged.StagingKey)
	assert.Error(t, err, "staging data should be cleaned up after a compliant upload")
}

func TestPackStagedObjects_RedundancyChecksEveryObjectInBatch(t *testing.T) {
	cfg, gdb, sdkMock := newPackingGateFixture(t, 10, 20)
	objA := sdk.NewEmptyObject()
	objB := sdk.NewEmptyObject()
	sdkMock.upload.finalizeVals = []*sdk.Object{objA, objB}
	// Empty SDK objects share a stable ID, so discriminate by the embedded key.
	cfg.ObjectFootprint = func(o *sdk.Object) core.SealedFootprint {
		if strings.Contains(string(o.Metadata()), "gate-a.dat") {
			return fakeGateFootprint{size: 100, encoded: 200}
		}
		return fakeGateFootprint{size: 100, encoded: 300}
	}

	// Sizes descend in the staging query, so objA pairs with the larger row.
	seedStagedObject(t, gdb, cfg, "gate-a.dat", make([]byte, 10))
	seedStagedObject(t, gdb, cfg, "gate-b.dat", make([]byte, 5))

	require.NoError(t, PackStagedObjects(context.Background(), cfg))

	rowA := findRow(t, gdb, "gate-a.dat")
	assert.Equal(t, models.RenterObjectStatusStaged, rowA.Status,
		"the missed object must revert to staged while the batch continues")

	rowB := findRow(t, gdb, "gate-b.dat")
	assert.Equal(t, models.RenterObjectStatusUploaded, rowB.Status,
		"the compliant object in the same batch must still upload")
	assert.Len(t, sdkMock.deletedObjs, 1,
		"only the missed object triggers orphan cleanup; the batch is checked per object")
}

func TestPackStagedObjects_RedundancySkipsWithoutConfig(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, gdb.AutoMigrate(&models.RenterObject{}))

	sdkMock := &gateSDK{mockSDK: &mockSDK{upload: newMockPackedUpload(nil, -1)}}
	obj := sdk.NewEmptyObject()
	sdkMock.upload.finalizeVals = []*sdk.Object{obj}

	// Component without a config manager: the gate must skip, not panic.
	component := &gateTestComponent{BaseComponent: &core.BaseComponent{}}
	component.SetDB(gdb)
	cfg := PackingLoopCfg{
		Component:      component,
		Logger:         core.NewLogger(nil, zap.NewNop()),
		SDK:            sdkMock,
		StagingBackend: NewMemoryStagingBackend(),
		SlabSize:       1024,
		ObjectFootprint: func(*sdk.Object) core.SealedFootprint {
			return fakeGateFootprint{size: 100, encoded: 100}
		},
	}

	seedStagedObject(t, gdb, cfg, "gate-noconfig.dat", []byte("payload"))
	require.NoError(t, PackStagedObjects(context.Background(), cfg))

	row := findRow(t, gdb, "gate-noconfig.dat")
	assert.Equal(t, models.RenterObjectStatusUploaded, row.Status,
		"an unavailable config must skip the gate exactly like the direct-upload path")
}

func TestPackStagedObjects_RedundancySkipsUnconfiguredShards(t *testing.T) {
	cfg, gdb, sdkMock := newPackingGateFixture(t, 0, 0)
	obj := sdk.NewEmptyObject()
	sdkMock.upload.finalizeVals = []*sdk.Object{obj}
	cfg.ObjectFootprint = func(*sdk.Object) core.SealedFootprint {
		return fakeGateFootprint{size: 100, encoded: 100}
	}

	seedStagedObject(t, gdb, cfg, "gate-noshards.dat", []byte("payload"))
	require.NoError(t, PackStagedObjects(context.Background(), cfg))

	row := findRow(t, gdb, "gate-noshards.dat")
	assert.Equal(t, models.RenterObjectStatusUploaded, row.Status,
		"zero data shards must skip the gate exactly like the direct-upload path")
}
