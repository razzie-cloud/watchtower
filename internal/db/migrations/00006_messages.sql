-- +goose Up
ALTER TABLE notifications ADD COLUMN message text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE notifications DROP COLUMN message;
