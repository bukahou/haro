-- 图片用上了没有：说一句带上它时先记上（占住），那一句没有收下再去掉；后台清「传了一直没发出去的」只看没记着的。
-- 以前就有的、旧版带上的都没记（旧版不写这一列）：清理时一张一张翻对话记录，找到编号的补记上，每张只翻一次。
-- +goose Up
ALTER TABLE attachments ADD COLUMN used_at INTEGER; -- 什么时候记的（Unix 秒）；NULL = 还没用上，或者旧版带上的、还没补记

-- +goose Down
ALTER TABLE attachments DROP COLUMN used_at;
