-- 小票怎么入的账、入的哪一次改动（撤销从这里找）；同一张图重复交时认得出来；读好以后找到的、和记过的账像同一笔的，模型怎么说。
-- 旧版不认识这几列：照样能存能读（都有默认值），入了账的小票、合并过的账目和平常的一样。
-- +goose Up
ALTER TABLE receipts ADD COLUMN photo_digests TEXT NOT NULL DEFAULT '{}'; -- JSON 对象：原图编号 → 存下来的那份的 SHA-256；入账以后也留着
ALTER TABLE receipts ADD COLUMN filed_by TEXT NOT NULL DEFAULT '';        -- owner 主人确认的 / auto 读得准直接入的；没入账的、以前入的为空
ALTER TABLE receipts ADD COLUMN merged INTEGER NOT NULL DEFAULT 0;        -- 1 = 合进了先前口头记过的一笔（expense_id 是那一笔）
ALTER TABLE receipts ADD COLUMN change_id TEXT NOT NULL DEFAULT '';       -- 入账的那次改动（changes.id）
ALTER TABLE receipts ADD COLUMN returned INTEGER NOT NULL DEFAULT 0;      -- 1 = 主人撤销过入账、退回来的：再读得准也不直接入账
ALTER TABLE receipts ADD COLUMN matching TEXT NOT NULL DEFAULT '{}';      -- 模型看过像同一笔的账目以后怎么说（JSON，见 Matching）

-- +goose Down
ALTER TABLE receipts DROP COLUMN matching;
ALTER TABLE receipts DROP COLUMN returned;
ALTER TABLE receipts DROP COLUMN change_id;
ALTER TABLE receipts DROP COLUMN merged;
ALTER TABLE receipts DROP COLUMN filed_by;
ALTER TABLE receipts DROP COLUMN photo_digests;
