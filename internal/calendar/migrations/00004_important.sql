-- 要紧的日程：它的提醒说完没人应，过一会儿再说一遍（internal/outreach）。旧程序写的时候不认得，有默认值；它改别的项时不动这一列。
-- +goose Up
ALTER TABLE events ADD COLUMN important INTEGER NOT NULL DEFAULT 0; -- 1 = 误了就补不回来（吃药、赶车、接人）

-- +goose Down
ALTER TABLE events DROP COLUMN important;
