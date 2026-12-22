-- +goose Up

ALTER TABLE user_settings
ADD COLUMN clear_mode INTEGER NOT NULL DEFAULT 0 CHECK (clear_mode IN (0, 1));

ALTER TABLE review_sessions
ADD COLUMN clear_mode INTEGER NOT NULL DEFAULT 0 CHECK (clear_mode IN (0, 1));

CREATE INDEX mining_captures_vocabulary
ON mining_captures (vocabulary_id)
WHERE vocabulary_id IS NOT NULL;

-- +goose Down

DROP INDEX mining_captures_vocabulary;
ALTER TABLE review_sessions DROP COLUMN clear_mode;
ALTER TABLE user_settings DROP COLUMN clear_mode;
