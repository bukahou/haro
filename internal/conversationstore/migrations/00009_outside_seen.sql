-- 每一轮记下模型看没看过别人写的内容（网页、邮件、日历邀请……）：yes / no；空 = 不知道（开始记之前的、旧版写的），
-- 那几轮有工具结果的当成看过。带给模型的那几轮按它决定删东西要不要先问；完整的记录里也记，按意思找到以前的对话时用。
-- 旧版不认识这一列：照样能存能读，它写的都是空。
-- +goose Up
ALTER TABLE turns ADD COLUMN outside_seen TEXT NOT NULL DEFAULT '';
ALTER TABLE transcript ADD COLUMN outside_seen TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE transcript DROP COLUMN outside_seen;
ALTER TABLE turns DROP COLUMN outside_seen;
