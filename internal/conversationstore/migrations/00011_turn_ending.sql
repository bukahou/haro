-- 每一轮记下怎么结束的：completed 说完、stopped 停下、failed 出错、incomplete 到了输出上限没说完；空 = 不知道（开始记之前的、
-- 旧版写的）。旧版不认识这一列：照样能存能读，它写的都是空。
-- +goose Up
ALTER TABLE turns ADD COLUMN ending TEXT NOT NULL DEFAULT '';
ALTER TABLE transcript ADD COLUMN ending TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE transcript DROP COLUMN ending;
ALTER TABLE turns DROP COLUMN ending;
