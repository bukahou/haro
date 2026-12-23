-- 临时安静（从什么时候到什么时候；NULL = 没有，过了的不清）和早晚简报的开关、时间。旧版不认识这几列：不看，改别的几项时也不碰；
-- 再升回来，原来定的还在（过了的临时安静就当没有）。
-- +goose Up
ALTER TABLE outreach_settings ADD COLUMN silence_from  INTEGER;                    -- Unix 秒
ALTER TABLE outreach_settings ADD COLUMN silence_until INTEGER;
ALTER TABLE outreach_settings ADD COLUMN briefings     TEXT NOT NULL DEFAULT '{}'; -- 哪一份 → {"off", "at"（从 0 点起多少分钟）}（JSON）；没写的跟着默认

-- +goose Down
ALTER TABLE outreach_settings DROP COLUMN briefings;
ALTER TABLE outreach_settings DROP COLUMN silence_until;
ALTER TABLE outreach_settings DROP COLUMN silence_from;
