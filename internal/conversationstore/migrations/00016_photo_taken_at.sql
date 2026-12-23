-- 照片自带的拍摄时间（照片里写着的当地时间，有的带时差；空 = 没有）：把发过的图当小票读时当参考。只记拍摄时间，不记拍摄地点。
-- 旧版不认识这一列：照样能存能读。
-- +goose Up
ALTER TABLE attachments ADD COLUMN taken_at TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE attachments DROP COLUMN taken_at;
