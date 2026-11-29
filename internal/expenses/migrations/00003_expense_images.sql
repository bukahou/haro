-- 一笔带几张图（一张长小票分几段拍、小票加刷卡单、订单页）：图按顺序另存一张表，小票和账目各一张；
-- 原来的单张图迁成第 1 张（position 0），原来那一列删掉（一个状态只存一处）。
-- revision：小票的图每改一次加一，后台解析只存最后一次的结果。
-- +goose Up
CREATE TABLE receipt_images (
	receipt_id    TEXT    NOT NULL,
	position      INTEGER NOT NULL, -- 0 起
	attachment_id TEXT    NOT NULL, -- internal/attachments 的文件
	PRIMARY KEY (receipt_id, position)
);
CREATE TABLE expense_images (
	expense_id    TEXT    NOT NULL,
	position      INTEGER NOT NULL,
	attachment_id TEXT    NOT NULL,
	PRIMARY KEY (expense_id, position)
);
-- 入账了的小票，图跟着账目（expense_images），小票这边不再记
INSERT INTO receipt_images (receipt_id, position, attachment_id) SELECT id, 0, attachment_id FROM receipts WHERE status != 'confirmed';
INSERT INTO expense_images (expense_id, position, attachment_id) SELECT id, 0, attachment_id FROM expenses WHERE attachment_id IS NOT NULL;
ALTER TABLE receipts DROP COLUMN attachment_id;
ALTER TABLE expenses DROP COLUMN attachment_id;
ALTER TABLE receipts ADD COLUMN revision INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE receipts DROP COLUMN revision;
ALTER TABLE expenses ADD COLUMN attachment_id TEXT;
ALTER TABLE receipts ADD COLUMN attachment_id TEXT NOT NULL DEFAULT '';
UPDATE receipts SET attachment_id = COALESCE((SELECT attachment_id FROM receipt_images WHERE receipt_id = receipts.id AND position = 0),
	(SELECT i.attachment_id FROM expense_images i WHERE i.expense_id = receipts.expense_id AND i.position = 0), '');
UPDATE expenses SET attachment_id = (SELECT attachment_id FROM expense_images WHERE expense_id = expenses.id AND position = 0);
DROP TABLE expense_images;
DROP TABLE receipt_images;
