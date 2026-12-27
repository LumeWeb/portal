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
    CONSTRAINT `uk_renter_spaces_user_protocol` UNIQUE (`user_id`, `protocol`)
);

CREATE INDEX `idx_renter_spaces_deleted_at` ON `renter_spaces` (`deleted_at`);

-- +goose Down
DROP TABLE `renter_spaces`;