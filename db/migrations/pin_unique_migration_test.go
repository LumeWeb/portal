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

const pinUniqueMigration = "20261227000000_pin_unique.sql"

// TestPinUniqueMigration runs the pin_unique migration up and down in isolation against
// in-memory SQLite, proving up purges soft-deleted pin rows so UNIQUE(upload_id, user_id)
// cannot collide with dead rows, and that down drops the index.
func TestPinUniqueMigration(t *testing.T) {
	content, err := fs.ReadFile(GetSQLite(), pinUniqueMigration)
	require.NoError(t, err)

	sqlDB, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })

	// The migration only touches `pins`; create a minimal pins table (mirroring
	// the init migration's columns) so we can seed soft-deleted and live rows.
	_, err = sqlDB.Exec(`CREATE TABLE pins (
		id         integer PRIMARY KEY AUTOINCREMENT,
		created_at datetime,
		updated_at datetime,
		deleted_at datetime,
		upload_id  integer,
		user_id    integer
	)`)
	require.NoError(t, err)

	// Seed one live row and one soft-deleted row for a different pair.
	_, err = sqlDB.Exec(`INSERT INTO pins (created_at, upload_id, user_id) VALUES (datetime('now'), 1, 1)`)
	require.NoError(t, err)
	_, err = sqlDB.Exec(`INSERT INTO pins (created_at, deleted_at, upload_id, user_id) VALUES (datetime('now'), datetime('now'), 2, 2)`)
	require.NoError(t, err)

	goose.SetTableName("goose_db_version_pu_test")
	goose.SetBaseFS(fstest.MapFS{
		pinUniqueMigration: &fstest.MapFile{Data: content},
	})
	require.NoError(t, goose.SetDialect("sqlite3"))

	ctx := context.Background()
	require.NoError(t, goose.RunContext(ctx, "up", sqlDB, "."))

	// Up purges soft-deleted rows before creating the unique index.
	var softDeletedCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM pins WHERE deleted_at IS NOT NULL`).Scan(&softDeletedCount)
	require.NoError(t, err)
	assert.Zero(t, softDeletedCount, "up migration must purge soft-deleted pin rows")

	// The unique index is enforced: duplicate (upload_id, user_id) is rejected.
	_, err = sqlDB.Exec(`INSERT INTO pins (created_at, upload_id, user_id) VALUES (datetime('now'), 1, 1)`)
	assert.Error(t, err, "duplicate (upload_id, user_id) must be rejected by the unique index")

	// The purged soft-deleted pair is free again — this is what makes unpin +
	// re-pin work at the database level.
	_, err = sqlDB.Exec(`INSERT INTO pins (created_at, upload_id, user_id) VALUES (datetime('now'), 2, 2)`)
	require.NoError(t, err)

	require.NoError(t, goose.RunContext(ctx, "down", sqlDB, "."))

	var indexCount int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='uk_pins_upload_user'`).Scan(&indexCount)
	require.NoError(t, err)
	assert.Zero(t, indexCount, "down migration must drop the unique index")

	// With the index gone, a duplicate insert succeeds again.
	_, err = sqlDB.Exec(`INSERT INTO pins (created_at, upload_id, user_id) VALUES (datetime('now'), 1, 1)`)
	require.NoError(t, err)
}
