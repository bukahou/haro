-- 小票记下交的时候主人用的语言（模型写给主人看的说明、建议的分类名用这种语言；重新读图照用）；
-- 账目记下明细的金额含不含税（NULL = 不知道）。明细行的通俗名、折扣对哪一行在 items 的 JSON 里，不用改表。
-- +goose Up
ALTER TABLE receipts ADD COLUMN language TEXT NOT NULL DEFAULT '';
ALTER TABLE expenses ADD COLUMN items_include_tax INTEGER;

-- +goose Down
ALTER TABLE expenses DROP COLUMN items_include_tax;
ALTER TABLE receipts DROP COLUMN language;
