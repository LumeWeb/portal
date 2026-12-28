package migrations

import (
	"context"
	"database/sql"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/mattn/go-sqlite3"
)

const uploadActiveUniqueMigration = "20261227130000_upload_active_unique.sql"

// TestUploadActiveUniqueMigration runs the migration up and down in isolation against
// in-memory SQLite: up dedupes ACTIVE duplicates keeping MIN(id), keeps one pin per user
// per group, remaps the rest and rebuilds with UNIQUE(protocol, hash, is_active); down reverts.
func TestUploadActiveUniqueMigration(t *testing.T) {
	content, err := fs.ReadFile(GetSQLite(), uploadActiveUniqueMigration)
	require.NoError(t, err)

	sqlDB, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })

	// Mirror the init migration's users/uploads/pins shape so every statement
	// in the migration (including the rebuild's column-for-column copy and FK
	// clauses) runs against a faithful schema.
	_, err = sqlDB.Exec(`CREATE TABLE users (
		id integer PRIMARY KEY AUTOINCREMENT
	)`)
	require.NoError(t, err)
	_, err = sqlDB.Exec(`CREATE TABLE uploads (
		id          integer PRIMARY KEY AUTOINCREMENT,
		created_at  datetime,
		updated_at  datetime,
		deleted_at  datetime,
		user_id     integer,
		hash        varbinary(64),
		cid_type    integer,
		mime_type   text,
		protocol    text,
		uploader_ip text,
		size        integer,
		metadata    JSON,
		CONSTRAINT fk_users_uploads FOREIGN KEY (user_id) REFERENCES users (id)
	)`)
	require.NoError(t, err)
	_, err = sqlDB.Exec(`CREATE UNIQUE INDEX idx_upload_hash_deleted_at ON uploads (hash, deleted_at)`)
	require.NoError(t, err)
	_, err = sqlDB.Exec(`CREATE TABLE pins (
		id        integer PRIMARY KEY AUTOINCREMENT,
		upload_id integer,
		user_id   integer,
		CONSTRAINT fk_pins_upload FOREIGN KEY (upload_id) REFERENCES uploads (id)
	)`)
	require.NoError(t, err)
	// The pin_unique migration (20261227000000) creates this index earlier in the
	// chain. Without it the collision seed below would not reproduce the abort.
	_, err = sqlDB.Exec(`CREATE UNIQUE INDEX uk_pins_upload_user ON pins (upload_id, user_id)`)
	require.NoError(t, err)

	// Three ACTIVE duplicates of (hash A1, protocol ipfs) -> ids 1,2,3; one
	// soft-deleted duplicate -> id 4. User 8 pins loser 2 AND keeper 1; user 9
	// pins BOTH losers 2 and 3 - both shapes collide on uk_pins_upload_user.
	for i := 0; i < 3; i++ {
		_, err = sqlDB.Exec(`INSERT INTO uploads (hash, protocol) VALUES (X'A1', 'ipfs')`)
		require.NoError(t, err)
	}
	_, err = sqlDB.Exec(`INSERT INTO uploads (hash, protocol, deleted_at) VALUES (X'A1', 'ipfs', '2026-01-01 00:00:00')`)
	require.NoError(t, err)
	for _, pin := range [][2]int{{2, 5}, {3, 6}, {1, 7}, {2, 8}, {1, 8}, {2, 9}, {3, 9}} {
		_, err = sqlDB.Exec(`INSERT INTO pins (upload_id, user_id) VALUES (?, ?)`, pin[0], pin[1])
		require.NoError(t, err)
	}

	goose.SetTableName("goose_db_version_uau_test")
	goose.SetBaseFS(fstest.MapFS{
		uploadActiveUniqueMigration: &fstest.MapFile{Data: content},
	})
	require.NoError(t, goose.SetDialect("sqlite3"))

	ctx := context.Background()
	require.NoError(t, goose.RunContext(ctx, "up", sqlDB, "."))

	// Up keeps MIN(id) per duplicated active group and leaves the
	// soft-deleted row untouched.
	var ids []int
	rows, err := sqlDB.Query(`SELECT id FROM uploads ORDER BY id`)
	require.NoError(t, err)
	for rows.Next() {
		var id int
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int{1, 4}, ids, "only the MIN(id) active row and the soft-deleted row must survive")

	// User 8's loser pin is deleted by the collision cleanup; its keeper pin
	// survives and every remaining pin points at the kept upload.
	var pinnedUploadIDs []int
	rows, err = sqlDB.Query(`SELECT upload_id FROM pins ORDER BY id`)
	require.NoError(t, err)
	for rows.Next() {
		var uploadID int
		require.NoError(t, rows.Scan(&uploadID))
		pinnedUploadIDs = append(pinnedUploadIDs, uploadID)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int{1, 1, 1, 1, 1}, pinnedUploadIDs, "all pins must point at the kept upload id")

	var loserPinCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM pins WHERE upload_id <> 1`).Scan(&loserPinCount)
	require.NoError(t, err)
	assert.Zero(t, loserPinCount, "no pin may remain on a losing duplicate")

	var keeperPinCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM pins WHERE upload_id = 1 AND user_id = 8`).Scan(&keeperPinCount)
	require.NoError(t, err)
	assert.Equal(t, 1, keeperPinCount, "user 8's keeper pin must survive the collision cleanup")

	var loserPairPinCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM pins WHERE upload_id = 1 AND user_id = 9`).Scan(&loserPairPinCount)
	require.NoError(t, err)
	assert.Equal(t, 1, loserPairPinCount, "user 9 keeps exactly one pin after remap (earliest pinned upload)")

	var hashIndexCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_uploads_hash'`).Scan(&hashIndexCount)
	require.NoError(t, err)
	assert.Equal(t, 1, hashIndexCount, "up migration must create the hash lookup index")

	// The table rebuild must leave the pins FK clause aimed at uploads.
	var pinsSchema string
	err = sqlDB.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'pins'`).Scan(&pinsSchema)
	require.NoError(t, err)
	assert.Contains(t, pinsSchema, "REFERENCES uploads", "pins FK clause must still reference uploads after the rebuild")
	assert.NotContains(t, pinsSchema, "uploads_new", "pins FK clause must not be left pointing at the staging table")

	// The unique index is enforced for active rows.
	_, err = sqlDB.Exec(`INSERT INTO uploads (hash, protocol) VALUES (X'A1', 'ipfs')`)
	assert.Error(t, err, "duplicate ACTIVE (protocol, hash) must be rejected by the unique index")

	// Soft-deleting the active row frees the slot: is_active recomputes to
	// NULL on UPDATE and a new active row with the same key inserts cleanly,
	// continuing the AUTOINCREMENT sequence past the highest copied id.
	_, err = sqlDB.Exec(`UPDATE uploads SET deleted_at = '2026-01-02 00:00:00' WHERE id = 1`)
	require.NoError(t, err)
	_, err = sqlDB.Exec(`INSERT INTO uploads (hash, protocol) VALUES (X'A1', 'ipfs')`)
	require.NoError(t, err, "active insert must succeed once the previous active row is soft-deleted")

	var maxID int
	err = sqlDB.QueryRow(`SELECT MAX(id) FROM uploads`).Scan(&maxID)
	require.NoError(t, err)
	assert.Equal(t, 5, maxID, "AUTOINCREMENT sequence must continue past the highest copied id")

	require.NoError(t, goose.RunContext(ctx, "down", sqlDB, "."))

	var indexCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='uk_uploads_protocol_hash_active'`).Scan(&indexCount)
	require.NoError(t, err)
	assert.Zero(t, indexCount, "down migration must drop the new unique index")

	var columnCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('uploads') WHERE name='is_active'`).Scan(&columnCount)
	require.NoError(t, err)
	assert.Zero(t, columnCount, "down migration must drop the generated column")

	var legacyIndexCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_upload_hash_deleted_at'`).Scan(&legacyIndexCount)
	require.NoError(t, err)
	assert.Equal(t, 1, legacyIndexCount, "down migration must restore idx_upload_hash_deleted_at")

	var newHashIndexCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_uploads_hash'`).Scan(&newHashIndexCount)
	require.NoError(t, err)
	assert.Zero(t, newHashIndexCount, "down migration must drop the hash lookup index")

	// With the generated column gone the table is plain again; unrelated rows
	// still insert cleanly and all copied data survived.
	_, err = sqlDB.Exec(`INSERT INTO uploads (hash, protocol) VALUES (X'B2', 'ipfs')`)
	require.NoError(t, err)

	var rowCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM uploads`).Scan(&rowCount)
	require.NoError(t, err)
	assert.Equal(t, 4, rowCount, "down migration must not lose rows")
}
