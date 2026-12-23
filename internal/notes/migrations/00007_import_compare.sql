-- 搬过来：正在整理的到了哪一步（整理、比对），草稿里的一条和这一份里的哪一条说的是同一件事。
-- +goose Up
ALTER TABLE note_imports ADD COLUMN comparing INTEGER NOT NULL DEFAULT 0; -- 1 = 都整理完了，正在比对；done、parts 数的是比对的几批
ALTER TABLE note_import_items ADD COLUMN related_item INTEGER;            -- 这一份里的哪一条（position）；NULL = 不是

-- +goose Down
ALTER TABLE note_import_items DROP COLUMN related_item;
ALTER TABLE note_imports DROP COLUMN comparing;
