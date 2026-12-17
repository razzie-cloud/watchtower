-- +goose Up
ALTER TABLE collection_deliveries ADD COLUMN field_errors jsonb NOT NULL DEFAULT '{}' CHECK(jsonb_typeof(field_errors)='object');
-- +goose Down
ALTER TABLE collection_deliveries DROP COLUMN field_errors;
