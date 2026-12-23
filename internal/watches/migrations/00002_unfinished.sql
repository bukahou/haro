-- 看到一半服务端就停了的：去看之前先记一笔，看完清掉。旧程序不认得这一列，有默认值。
-- +goose Up
ALTER TABLE watches ADD COLUMN unfinished INTEGER NOT NULL DEFAULT 0; -- 连着几次开始看了、没看完

-- +goose Down
ALTER TABLE watches DROP COLUMN unfinished;
