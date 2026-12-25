-- 主人说过别记的一轮，对话的摘要里还有没有它：0 = 可能还有（说的时候早就压进去了，要从旧摘要里去掉；旧版标下的都算），1 = 没有了（压的时候跳过了，或者已经去掉了）。
-- 旧版程序不看这一列，照样跳过；它标下的是 0，升回来再看一遍。
-- +goose Up
ALTER TABLE unremembered_turns ADD COLUMN left_summary INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE unremembered_turns DROP COLUMN left_summary;
