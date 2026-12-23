-- 查完了怎么告诉主人。untold：查完了还没告诉他（和查完写在一起，告诉成了才清掉）：告诉之前服务端重启的，下次启动接着告诉。
-- tell_aloud：他说了查完马上说出来；language、from_outside：说的那句用哪种语言、问题是不是看得到别人写的内容时写下的。
-- 以前的都当成告诉过了。旧版不认识这几列：照样能存能读，它查完的不会再告诉一遍。
-- +goose Up
ALTER TABLE research_tasks ADD COLUMN untold       INTEGER NOT NULL DEFAULT 0;
ALTER TABLE research_tasks ADD COLUMN tell_aloud   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE research_tasks ADD COLUMN language     TEXT    NOT NULL DEFAULT '';
ALTER TABLE research_tasks ADD COLUMN from_outside INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE research_tasks DROP COLUMN from_outside;
ALTER TABLE research_tasks DROP COLUMN language;
ALTER TABLE research_tasks DROP COLUMN tell_aloud;
ALTER TABLE research_tasks DROP COLUMN untold;
