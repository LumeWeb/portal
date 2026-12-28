-- +goose Up

-- SaveUpload's First()-then-Create let two concurrent first uploads of the same (protocol,
-- hash) both win; dedupe ACTIVE duplicates keeping MIN(id), remapping pins off losers via
-- fk_pins_upload first so the unique index below can be created safely.

-- One user holding pins on several uploads of the same active group collides once remap
-- collapses them all onto the keeper (uk_pins_upload_user, migration 20261227000000).
-- Keep only each user's earliest pinned upload per group; drop the rest before remap.
DELETE FROM pins
 WHERE EXISTS (
        SELECT 1
          FROM pins q
          JOIN uploads qu ON qu.id = q.upload_id AND qu.deleted_at IS NULL
          JOIN uploads pu ON pu.id = pins.upload_id AND pu.deleted_at IS NULL
         WHERE q.user_id = pins.user_id
           AND qu.protocol = pu.protocol
           AND qu.hash = pu.hash
           AND qu.id < pu.id);

-- FK enforcement is OFF on this stack (SQLite default, no _pragma in the repo's DSN), so
-- the table rebuild below can drop and rename freely.

UPDATE pins
   SET upload_id = (
        SELECT MIN(k.id)
          FROM uploads k
         WHERE k.deleted_at IS NULL
           AND k.protocol = (SELECT u.protocol FROM uploads u WHERE u.id = pins.upload_id)
           AND k.hash = (SELECT u.hash FROM uploads u WHERE u.id = pins.upload_id))
 WHERE pins.upload_id IN (
        SELECT u.id
          FROM uploads u
         WHERE u.deleted_at IS NULL
           AND EXISTS (
                SELECT 1
                  FROM uploads k2
                 WHERE k2.deleted_at IS NULL
                   AND k2.protocol = u.protocol
                   AND k2.hash = u.hash
                   AND k2.id < u.id));

DELETE FROM uploads
 WHERE deleted_at IS NULL
   AND EXISTS (
        SELECT 1
          FROM uploads k
         WHERE k.deleted_at IS NULL
           AND k.protocol = uploads.protocol
           AND k.hash = uploads.hash
           AND k.id < uploads.id);

-- SQLite rejects ADD COLUMN of a STORED generated column on a non-empty table (verified on
-- mattn/go-sqlite3 v1.14.52, bundled SQLite 3.53.4), so rebuild instead; the column set
-- mirrors 20250308183521_init.sql, which no later migration altered.
CREATE TABLE uploads_new (
    `id`          integer PRIMARY KEY AUTOINCREMENT,
    `created_at`  datetime,
    `updated_at`  datetime,
    `deleted_at`  datetime,
    `user_id`     integer,
    `hash`        varbinary(64),
    `cid_type`    integer,
    `mime_type`   text,
    `protocol`    text,
    `uploader_ip` text,
    `size`        integer,
    `metadata`    JSON,
    `is_active`   INTEGER GENERATED ALWAYS AS (CASE WHEN deleted_at IS NULL THEN 1 ELSE NULL END) STORED,
    CONSTRAINT `fk_users_uploads` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`)
);

INSERT INTO uploads_new (`id`, `created_at`, `updated_at`, `deleted_at`, `user_id`, `hash`, `cid_type`, `mime_type`, `protocol`, `uploader_ip`, `size`, `metadata`)
    SELECT `id`, `created_at`, `updated_at`, `deleted_at`, `user_id`, `hash`, `cid_type`, `mime_type`, `protocol`, `uploader_ip`, `size`, `metadata`
      FROM uploads;

DROP TABLE uploads;

ALTER TABLE uploads_new RENAME TO uploads;

-- DROP TABLE removed the old indexes; recreate the survivors (init + uploads_stats_index).
-- idx_upload_hash_deleted_at is skipped — it enforced nothing for active rows — but its
-- leading hash column served hash-only pin lookups, so idx_uploads_hash replaces it.
CREATE INDEX `idx_uploads_deleted_at` ON uploads (`deleted_at`);

CREATE INDEX IF NOT EXISTS idx_uploads_protocol_mime_deleted ON uploads(`protocol`, `mime_type`, `deleted_at`);

CREATE INDEX idx_uploads_hash ON uploads (`hash`);

CREATE UNIQUE INDEX uk_uploads_protocol_hash_active ON uploads (protocol, hash, is_active);

-- +goose Down

DROP INDEX idx_uploads_hash;

DROP INDEX uk_uploads_protocol_hash_active;

ALTER TABLE uploads DROP COLUMN is_active;

CREATE UNIQUE INDEX idx_upload_hash_deleted_at ON uploads (hash, deleted_at);