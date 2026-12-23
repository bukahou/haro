-- 有终点的（等到了就停）；到期了问主人要不要接着盯。旧程序不认得这两列，有默认值：它写的都是一直盯到期、问过也不记。
-- +goose Up
ALTER TABLE watches ADD COLUMN once INTEGER NOT NULL DEFAULT 0;   -- 1 = 等到了告诉他一次就停（主人改得了的，记进改动记录）
ALTER TABLE watches ADD COLUMN let_go INTEGER NOT NULL DEFAULT 0; -- 1 = 到期了，主人说不盯了：不再问

-- +goose Down
ALTER TABLE watches DROP COLUMN let_go;
ALTER TABLE watches DROP COLUMN once;
