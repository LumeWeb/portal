-- +goose Up

CREATE TABLE `space_registry`
(
    `id`                integer PRIMARY KEY AUTOINCREMENT,
    `created_at`        datetime,
    `updated_at`        datetime,
    `deleted_at`        datetime,
    `user_id`           integer NOT NULL,
    `protocol`          text NOT NULL,
    `space_public_key`  text NOT NULL,
    `space_key_seed`    text NOT NULL,
    `status`            text NOT NULL DEFAULT 'active',
    CONSTRAINT `uk_space_registry_user_protocol` UNIQUE (`user_id`, `protocol`)
);

CREATE INDEX `idx_space_registry_deleted_at` ON `space_registry` (`deleted_at`);

-- +goose Down
DROP TABLE `space_registry`;