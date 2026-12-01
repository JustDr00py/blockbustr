-- Indexes for the two foreign keys to items that had none: deleting an
-- item (a catalog library's cleanup removes ~200k) scanned user_data and
-- user_series_release once per item.

-- +goose Up
CREATE INDEX IF NOT EXISTS user_data_item_idx ON user_data (item_id);
CREATE INDEX IF NOT EXISTS user_series_release_series_idx ON user_series_release (series_id);

-- +goose Down
DROP INDEX IF EXISTS user_series_release_series_idx;
DROP INDEX IF EXISTS user_data_item_idx;
