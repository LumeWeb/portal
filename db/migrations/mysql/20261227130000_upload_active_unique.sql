-- +goose Up

-- SaveUpload's First()-then-Create let two concurrent first uploads of the same (protocol,
-- hash) both win; dedupe ACTIVE duplicates keeping MIN(id), remapping pins off losers via
-- fk_pins_upload first so the unique index below can be created safely.

-- A user can hold pins on both a losing duplicate and its group's keeper; the remap below
-- would collide on uk_pins_upload_user (migration 20261227000000) and abort the deploy, so
-- drop the colliding loser pin first (self-join: MySQL forbids EXISTS on the target table).
DELETE p FROM pins p
JOIN (
    SELECT u.id AS dup_id,
           (SELECT MIN(k.id)
              FROM uploads k
             WHERE k.deleted_at IS NULL
               AND k.protocol = u.protocol
               AND k.hash = u.hash) AS keep_id
      FROM uploads u
     WHERE u.deleted_at IS NULL
       AND EXISTS (
             SELECT 1
               FROM uploads k2
              WHERE k2.deleted_at IS NULL
                AND k2.protocol = u.protocol
                AND k2.hash = u.hash
                AND k2.id < u.id)
) m ON m.dup_id = p.upload_id
JOIN pins k ON k.upload_id = m.keep_id AND k.user_id = p.user_id;

UPDATE pins p
JOIN (
    SELECT u.id AS dup_id,
           (SELECT MIN(k.id)
              FROM uploads k
             WHERE k.deleted_at IS NULL
               AND k.protocol = u.protocol
               AND k.hash = u.hash) AS keep_id
      FROM uploads u
     WHERE u.deleted_at IS NULL
       AND EXISTS (
             SELECT 1
               FROM uploads k2
              WHERE k2.deleted_at IS NULL
                AND k2.protocol = u.protocol
                AND k2.hash = u.hash
                AND k2.id < u.id)
) m ON m.dup_id = p.upload_id
   SET p.upload_id = m.keep_id;

DELETE u FROM uploads u
JOIN (
    SELECT protocol, hash, MIN(id) AS keep_id
      FROM uploads
     WHERE deleted_at IS NULL
     GROUP BY protocol, hash
    HAVING COUNT(*) > 1
) d ON d.protocol = u.protocol AND d.hash = u.hash
   AND u.id <> d.keep_id AND u.deleted_at IS NULL;

ALTER TABLE uploads
    ADD COLUMN is_active TINYINT
        GENERATED ALWAYS AS (IF(deleted_at IS NULL, 1, NULL)) VIRTUAL;

CREATE UNIQUE INDEX uk_uploads_protocol_hash_active
    ON uploads (protocol(255), hash, is_active);

-- Inert since SaveUpload always resolves by (hash, protocol); the new index
-- supersedes it. See 20250308183521_init.sql.
DROP INDEX idx_upload_hash_deleted_at ON uploads;

-- +goose Down

DROP INDEX uk_uploads_protocol_hash_active ON uploads;

ALTER TABLE uploads DROP COLUMN is_active;

CREATE UNIQUE INDEX idx_upload_hash_deleted_at ON uploads (hash, deleted_at);