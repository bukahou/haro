-- 删掉的账目先留着（能找回），满了留的天数再由每天的清理连原图一起彻底删；从账目里去掉的图也一样，文件先不删。
-- receipt_id：这笔账来自哪张小票（空 = 手记的，或者小票的记录早就清掉了）。
-- +goose Up
ALTER TABLE expenses ADD COLUMN deleted_at INTEGER;                -- 什么时候删的；NULL = 在用
ALTER TABLE expenses ADD COLUMN receipt_id TEXT NOT NULL DEFAULT '';
UPDATE expenses SET receipt_id = COALESCE((SELECT id FROM receipts WHERE expense_id = expenses.id), '');
CREATE INDEX expenses_deleted ON expenses (deleted_at) WHERE deleted_at IS NOT NULL;
CREATE TABLE removed_images (
	attachment_id TEXT    PRIMARY KEY, -- internal/attachments 的文件
	expense_id    TEXT    NOT NULL,
	person        TEXT    NOT NULL,
	removed_at    INTEGER NOT NULL
);

-- +goose Down
DROP TABLE removed_images;
DROP INDEX expenses_deleted;
ALTER TABLE expenses DROP COLUMN receipt_id;
ALTER TABLE expenses DROP COLUMN deleted_at;
