-- 图片最近一次被哪一句带上是什么时候：说这句的时候先占住，后台清「传了一直没发出去的」时不碰刚占住的。有没有哪一句真的用上，看对话记录里
-- 有没有它的编号，不看这一列：旧版不写它，旧版发出去的图照样留着。
-- +goose Up
ALTER TABLE attachments ADD COLUMN claimed_at INTEGER; -- Unix 秒；NULL = 没有带上过（或者是旧版带上的）

-- +goose Down
ALTER TABLE attachments DROP COLUMN claimed_at;
