-- +goose Up

-- Soft-deleted pin rows would collide with UNIQUE(upload_id, user_id) and break
-- re-pinning after unpin; pre-launch there is no data to dedupe, so purge the dead
-- rows here. DeletePin is now a hard delete going forward.
DELETE FROM `pins` WHERE `deleted_at` IS NOT NULL;

CREATE UNIQUE INDEX `uk_pins_upload_user` ON `pins` (`upload_id`, `user_id`);

-- +goose Down

DROP INDEX `uk_pins_upload_user` ON `pins`;