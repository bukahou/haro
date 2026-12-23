-- 记忆合成一页、满 30 天真的删：背景的每一条放在哪一组、来自哪几轮、主人看过没有；去掉的另放一张表（能找回）；不让记的几轮；自动记的开关。
-- 升级之前的背景都当成看过。旧程序不认得这些：照样能读能写；它看不到去掉了的几条（不会又冒出来），它写的条目没有分组，来自哪一轮照旧写在 source_* 两列。
-- +goose Up
ALTER TABLE backstory_items ADD COLUMN topic TEXT NOT NULL DEFAULT ''; -- memorytopic.Topic；空 = 还没分
ALTER TABLE backstory_items ADD COLUMN created_at INTEGER;             -- 第一次记下的时间（之后改写、合并还是它）；NULL = 旧程序写的
ALTER TABLE backstory_items ADD COLUMN seen_at INTEGER;                -- 主人什么时候看过；NULL = 没看过
UPDATE backstory_items SET created_at = updated_at, seen_at = updated_at;
-- 每一条来自哪几轮（在用的、去掉了的都在）：删了一条对话，只从它来的几条跟着看不到，恢复了又回来
CREATE TABLE backstory_sources (
	item_id TEXT    NOT NULL,
	person  TEXT    NOT NULL,
	seq     INTEGER NOT NULL,
	thread  TEXT    NOT NULL,
	PRIMARY KEY (item_id, seq)
);
CREATE INDEX backstory_sources_thread ON backstory_sources (person, thread);
-- 以前只记着最近的一轮：那条对话已经删了的不记，不然别的对话里也提到过的跟着没了
INSERT INTO backstory_sources (item_id, person, seq, thread) SELECT id, person, source_seq, COALESCE(source_thread, '') FROM backstory_items WHERE source_seq IS NOT NULL
	AND NOT EXISTS (SELECT 1 FROM threads h WHERE h.person = backstory_items.person AND h.thread = backstory_items.source_thread AND h.deleted_at IS NOT NULL);
CREATE TABLE backstory_removed (
	id         TEXT    PRIMARY KEY,
	person     TEXT    NOT NULL,
	text       TEXT    NOT NULL,
	topic      TEXT    NOT NULL DEFAULT '',
	edited     INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER,
	updated_at INTEGER NOT NULL,
	removed_at INTEGER NOT NULL               -- 主人什么时候去掉的（Unix 秒）：满 30 天彻底删
);
CREATE INDEX backstory_removed_person ON backstory_removed (person, removed_at);
ALTER TABLE backstory_state ADD COLUMN auto INTEGER NOT NULL DEFAULT 1; -- 0 = 主人关了自动记：不再整理，已经记下的照样带
-- 主人不让记的几轮，按说话的时间认（正在答的那一轮还没有编号）：不进背景记录，也不按意思找
CREATE TABLE unremembered_turns (
	person TEXT    NOT NULL,
	thread TEXT    NOT NULL,
	at     INTEGER NOT NULL,
	PRIMARY KEY (person, thread, at)
);
-- 彻底删对话时：图片的记录先删，文件随后删；没删成的留在这里，下次接着删
CREATE TABLE purged_images (id TEXT PRIMARY KEY, person TEXT NOT NULL);
-- 彻底删对话以前，这个人的轮次编到第几了：编号不重用
CREATE TABLE last_seqs (person TEXT PRIMARY KEY, seq INTEGER NOT NULL);

-- +goose Down
DROP TABLE last_seqs;
DROP TABLE purged_images;
DROP TABLE unremembered_turns;
ALTER TABLE backstory_state DROP COLUMN auto;
DROP TABLE backstory_removed;
DROP TABLE backstory_sources;
ALTER TABLE backstory_items DROP COLUMN seen_at;
ALTER TABLE backstory_items DROP COLUMN created_at;
ALTER TABLE backstory_items DROP COLUMN topic;
