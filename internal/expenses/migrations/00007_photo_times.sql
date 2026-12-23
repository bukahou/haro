-- 小票的原图自带的拍摄时间（照片里写着的当地时间，有的带时差）：读小票时当参考。JSON 对象：原图编号 → 时间；没有的不在里面。
-- 只记拍摄时间，不记拍摄地点。旧版不认识这一列：照样能存能读，只是没有时间可参考。
-- +goose Up
ALTER TABLE receipts ADD COLUMN photo_times TEXT NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE receipts DROP COLUMN photo_times;
