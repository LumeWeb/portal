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

const spaceRegistryMigration = "20261227120000_space_registry.sql"

// TestSpaceRegistryMigration runs the space_registry migration up and down in
// isolation (only this file in the goose FS) against in-memory SQLite, then
// proves UNIQUE(user_id, protocol) rejects a duplicate registration.
func TestSpaceRegistryMigration(t *testing.T) {
	content, err := fs.ReadFile(GetSQLite(), spaceRegistryMigration)
	require.NoError(t, err)

	sqlDB, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })

	goose.SetTableName("goose_db_version_sr_test")
	goose.SetBaseFS(fstest.MapFS{
		spaceRegistryMigration: &fstest.MapFile{Data: content},
	})
	require.NoError(t, goose.SetDialect("sqlite3"))

	ctx := context.Background()
	err = goose.RunContext(ctx, "up", sqlDB, ".")
	require.NoError(t, err)

	var tableName string
	err = sqlDB.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='space_registry'`).Scan(&tableName)
	assert.NoError(t, err)
	assert.Equal(t, "space_registry", tableName)

	_, err = sqlDB.Exec(`INSERT INTO space_registry (user_id, protocol, space_public_key, space_key_seed, status) VALUES (1, 'sia', 'pubkey-hex', 'seed-hex', 'active')`)
	require.NoError(t, err)

	_, err = sqlDB.Exec(`INSERT INTO space_registry (user_id, protocol, space_public_key, space_key_seed, status) VALUES (1, 'sia', 'other-pubkey', 'other-seed', 'active')`)
	assert.Error(t, err, "duplicate (user_id, protocol) must be rejected")

	err = goose.RunContext(ctx, "down", sqlDB, ".")
	require.NoError(t, err)

	var count int
	err = sqlDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='space_registry'`).Scan(&count)
	require.NoError(t, err)
	assert.Zero(t, count, "down migration must drop space_registry")
}