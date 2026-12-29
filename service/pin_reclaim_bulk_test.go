package service

import (
	"context"
	"testing"

	mh "github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db/models"
)

func TestReclaimBulkActivePinCounts(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, gdb.AutoMigrate(&models.Pin{}, &models.Upload{}, &models.User{}))

	user := models.User{Email: "bulk-pin-counts@example.com"}
	require.NoError(t, gdb.Create(&user).Error)

	var ids []uint
	for _, seed := range []string{"bulk-active", "bulk-soft-deleted", "bulk-unpinned"} {
		hash, err := mh.Sum([]byte(seed), mh.SHA2_256, -1)
		require.NoError(t, err)
		upload := models.Upload{UserID: user.ID, Hash: hash, Protocol: "sia", Size: 1}
		require.NoError(t, gdb.Create(&upload).Error)
		ids = append(ids, upload.ID)
	}

	require.NoError(t, gdb.Create(&models.Pin{UploadID: ids[0], UserID: user.ID}).Error)
	require.NoError(t, gdb.Create(&models.Pin{UploadID: ids[0], UserID: user.ID}).Error)
	softDeleted := models.Pin{UploadID: ids[1], UserID: user.ID}
	require.NoError(t, gdb.Create(&softDeleted).Error)
	require.NoError(t, gdb.Delete(&softDeleted).Error)

	p := &PinServiceDefault{BaseComponent: &core.BaseComponent{}}
	p.SetDB(gdb)

	counts, err := p.bulkActivePinCounts(context.Background(), ids)
	require.NoError(t, err)
	assert.Len(t, counts, 1, "only uploads with active pins may appear in the result")
	assert.EqualValues(t, 2, counts[ids[0]])

	empty, err := p.bulkActivePinCounts(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
}
