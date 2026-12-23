-- 用哪一档模型：每条对话记着自己选的（threads.tier；空 = 平常的），每一轮、每份换掉的回答记着是哪一档答的（daily 平常的、hard 难题；
-- 空 = 不知道，开始记之前的、旧版写的）。旧版不认识这一列：照样能存能读，都用平常的那档答，它写的轮次都是空。
-- +goose Up
ALTER TABLE threads ADD COLUMN tier TEXT NOT NULL DEFAULT '';
ALTER TABLE turns ADD COLUMN tier TEXT NOT NULL DEFAULT '';
ALTER TABLE transcript ADD COLUMN tier TEXT NOT NULL DEFAULT '';
ALTER TABLE turn_versions ADD COLUMN tier TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE turn_versions DROP COLUMN tier;
ALTER TABLE transcript DROP COLUMN tier;
ALTER TABLE turns DROP COLUMN tier;
ALTER TABLE threads DROP COLUMN tier;
