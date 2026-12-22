-- 每轮都带着的分两种：永远带着的（忌口、过敏、称呼）和放得下才带的；记事能改了，记下什么时候改的。
-- +goose Up
ALTER TABLE notes ADD COLUMN essential INTEGER;  -- 1 = 永远带着；0 = 不是；NULL = 没标过（加这一列之前记的、旧程序记的）
ALTER TABLE notes ADD COLUMN updated_at INTEGER; -- Unix 秒（UTC）；NULL = 没改过

-- +goose Down
ALTER TABLE notes DROP COLUMN updated_at;
ALTER TABLE notes DROP COLUMN essential;
