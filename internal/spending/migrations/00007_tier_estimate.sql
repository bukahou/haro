-- 每笔花费多记两样：
--   tier：算哪一档模型的（daily 平常的、hard 难题；空 = 开始记之前的、旧版写的，都当平常的）。难题每月的上限按它合计，换型号也不断。
--   estimate_micros：被打断、出错的调用不知道的那部分往多了估是多少（币种同 currency）；NULL = 没有要估的。amount_micros 照旧只记知道的，
--   判断上限时两样加起来。
-- 旧版不认识这两列：照样能存能读。
-- +goose Up
ALTER TABLE charges ADD COLUMN tier TEXT NOT NULL DEFAULT '';
ALTER TABLE charges ADD COLUMN estimate_micros INTEGER;

-- +goose Down
ALTER TABLE charges DROP COLUMN estimate_micros;
ALTER TABLE charges DROP COLUMN tier;
