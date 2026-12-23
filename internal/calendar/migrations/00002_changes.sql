-- 改动记录、默认提醒要用的两列（旧程序写的时候不认得它们，都有默认值）。
-- +goose Up
ALTER TABLE events ADD COLUMN split_from TEXT NOT NULL DEFAULT '';         -- 「只改这一次」「这一次和以后」拆出来的：原来那条的编号；空 = 不是
ALTER TABLE events ADD COLUMN alerts_defaulted INTEGER NOT NULL DEFAULT 0; -- 1 = 提醒是 haro 按默认补的，不是主人定的

-- +goose Down
ALTER TABLE events DROP COLUMN alerts_defaulted;
ALTER TABLE events DROP COLUMN split_from;
