-- 彻底删除到期的账号一直没成（有一处的库关着、出错）：从什么时候起、卡在哪几处。NULL = 没有这回事。
-- +goose Up
ALTER TABLE accounts ADD COLUMN erasure_failing_since INTEGER;                   -- 第一次没成的时间（Unix 秒）
ALTER TABLE accounts ADD COLUMN erasure_blocked_by TEXT NOT NULL DEFAULT '[]'; -- 最近一次卡在哪几处（JSON）；不写报错的原文

-- +goose Down
ALTER TABLE accounts DROP COLUMN erasure_blocked_by;
ALTER TABLE accounts DROP COLUMN erasure_failing_since;
