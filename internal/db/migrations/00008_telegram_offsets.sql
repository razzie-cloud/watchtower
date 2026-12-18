-- +goose Up
-- Early development databases applied version 7 with the cursor on telegram_bot.
-- Keep existing per-bot offsets authoritative on databases already using them.
CREATE TABLE IF NOT EXISTS telegram_offsets (
 bot bigint PRIMARY KEY, next_update bigint NOT NULL DEFAULT 0, updated timestamptz NOT NULL DEFAULT now()
);

-- +goose StatementBegin
DO $$
BEGIN
 IF EXISTS (SELECT FROM pg_attribute WHERE attrelid='telegram_bot'::regclass
            AND attname='next_update' AND NOT attisdropped) THEN
   INSERT INTO telegram_offsets(bot,next_update)
   SELECT bot,next_update FROM telegram_bot WHERE bot<>0
   ON CONFLICT(bot) DO NOTHING;
 END IF;
END $$;
-- +goose StatementEnd

CREATE UNIQUE INDEX IF NOT EXISTS telegram_one_test ON telegram_jobs(generation) WHERE notice IS NULL;

-- +goose Down
-- Both objects belong to the current version 7 schema.
SELECT 1;
