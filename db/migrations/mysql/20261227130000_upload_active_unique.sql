-- +goose Up

-- SaveUpload's First()-then-Create let two concurrent first uploads of the same (protocol,
-- hash) both win; dedupe ACTIVE duplicates keeping MIN(id), remapping pins off losers via
-- fk_pins_upload first so the unique index below can be created safely.

-- One user holding pins on several uploads of the same active group collides once remap
-- collapses them onto the keeper (uk_pins_upload_user). Keep each user's earliest pinned
-- upload per group; multi-table DELETE because MySQL forbids EXISTS on the target table.
DELETE p FROM pins p
JOIN uploads pu ON pu.id = p.upload_id AND pu.deleted_at IS NULL
JOIN pins q ON q.user_id = p.user_id
JOIN uploads qu ON qu.id = q.upload_id AND qu.deleted_at IS NULL
   AND qu.protocol = pu.protocol AND qu.hash = pu.hash
   AND qu.id < pu.id;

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

-- The legacy unique index enforced nothing for active rows (NULL deleted_at values are
-- distinct), but its leading hash column served hash-only pin lookups the new
-- protocol-leading unique index cannot. Restore a plain hash index.
DROP INDEX idx_upload_hash_deleted_at ON uploads;

CREATE INDEX idx_uploads_hash ON uploads (hash);

-- +goose Down

DROP INDEX idx_uploads_hash ON uploads;

DROP INDEX uk_uploads_protocol_hash_active ON uploads;

ALTER TABLE uploads DROP COLUMN is_active;

CREATE UNIQUE INDEX idx_upload_hash_deleted_at ON uploads (hash, deleted_at);