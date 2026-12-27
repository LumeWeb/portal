-- +goose Up

CREATE TABLE `space_registry`
(
    `id`                bigint unsigned NOT NULL AUTO_INCREMENT,
    `created_at`        datetime(3) DEFAULT NULL,
    `updated_at`        datetime(3) DEFAULT NULL,
    `deleted_at`        datetime(3) DEFAULT NULL,
    `user_id`           bigint unsigned NOT NULL,
    `protocol`          varchar(50) NOT NULL,
    `space_public_key`  varchar(64) NOT NULL,
    `space_key_seed`    varchar(64) NOT NULL,
    `status`            varchar(20) NOT NULL DEFAULT 'active',
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_space_registry_user_protocol` (`user_id`, `protocol`),
    KEY `idx_space_registry_deleted_at` (`deleted_at`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE `space_registry`;