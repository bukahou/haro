-- App 里发的文件（PDF、文字文件）和图片记在同一张表：占住、清没发出去的、跟着对话彻底删都是同一套。
-- 旧版程序当成一张取不到的图：不带给模型。退回旧版期间清掉的，它只删记录，文件（在另一个目录）留在盘上；升回来只在日志里报有几个（reportOrphanImages），不自动删。
-- +goose Up
ALTER TABLE attachments ADD COLUMN kind TEXT NOT NULL DEFAULT '';     -- 空 = 图片；pdf、text = 文件
ALTER TABLE attachments ADD COLUMN name TEXT NOT NULL DEFAULT '';     -- 文件原来的名字
ALTER TABLE attachments ADD COLUMN pages INTEGER NOT NULL DEFAULT 0;  -- PDF 有几页
ALTER TABLE attachments ADD COLUMN runes INTEGER NOT NULL DEFAULT 0;  -- 文字文件有几个字
ALTER TABLE turns ADD COLUMN files_withheld INTEGER NOT NULL DEFAULT 0; -- 1 = 这一轮发的文件不再带给模型
ALTER TABLE transcript ADD COLUMN files TEXT NOT NULL DEFAULT '';       -- 主人这一句发的文件（JSON）：旧版程序重写消息时会丢掉，读的时候照这里补

-- +goose Down
ALTER TABLE transcript DROP COLUMN files;
ALTER TABLE turns DROP COLUMN files_withheld;
ALTER TABLE attachments DROP COLUMN runes;
ALTER TABLE attachments DROP COLUMN pages;
ALTER TABLE attachments DROP COLUMN name;
ALTER TABLE attachments DROP COLUMN kind;
