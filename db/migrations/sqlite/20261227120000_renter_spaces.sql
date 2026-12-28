-- +goose Up

CREATE TABLE `renter_spaces`
(
    `id`                integer PRIMARY KEY AUTOINCREMENT,
    `created_at`        datetime,
    `updated_at`        datetime,
    `deleted_at`        datetime,
    `user_id`           integer NOT NULL,
    `protocol`          text NOT NULL,
    `space_public_key`  text NOT NULL,
    `space_key_seed`    text NOT NULL,
    `sync_cursor`       text
);

-- Uniqueness covers live rows only, matching GORM's deleted_at scoping.
CREATE UNIQUE INDEX `uk_renter_spaces_user_protocol_active` ON `renter_spaces` (`user_id`, `protocol`) WHERE `deleted_at` IS NULL;

CREATE INDEX `idx_renter_spaces_deleted_at` ON `renter_spaces` (`deleted_at`);

-- +goose Down
DROP TABLE `renter_spaces`;