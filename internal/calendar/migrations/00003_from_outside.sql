-- 标题、地点、备注是谁写的（旧程序写的时候不认得，有默认值）。
-- +goose Up
ALTER TABLE events ADD COLUMN from_outside INTEGER NOT NULL DEFAULT 0; -- 1 = 模型看得到别人写的内容（网页、邮件……）时写下的

-- +goose Down
ALTER TABLE events DROP COLUMN from_outside;
