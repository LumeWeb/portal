-- +goose Up

CREATE TABLE `renter_spaces`
(
    `id`                bigint unsigned NOT NULL AUTO_INCREMENT,
    `created_at`        datetime(3) DEFAULT NULL,
    `updated_at`        datetime(3) DEFAULT NULL,
    `deleted_at`        datetime(3) DEFAULT NULL,
    `user_id`           bigint unsigned NOT NULL,
    `protocol`          varchar(50) NOT NULL,
    `space_public_key`  varchar(64) NOT NULL,
    `space_key_seed`    varchar(64) NOT NULL,
    `is_active`         TINYINT GENERATED ALWAYS AS (IF(deleted_at IS NULL, 1, NULL)) VIRTUAL,
    `sync_cursor`       longtext,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_renter_spaces_user_protocol_active` (`user_id`, `protocol`, `is_active`),
    KEY `idx_renter_spaces_deleted_at` (`deleted_at`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE `renter_spaces`;