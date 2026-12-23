-- 记忆合成一页：每条放在哪一组、是哪条对话的哪一轮说的、haro 自己记的主人看过没有。升级之前记的都当成看过。
-- 旧程序不认得这几列：照样能读能写，它记的没有分组、不知道哪一轮，再升上来当成新记的。
-- +goose Up
ALTER TABLE notes ADD COLUMN topic TEXT NOT NULL DEFAULT ''; -- memorytopic.Topic；空 = 还没分
ALTER TABLE notes ADD COLUMN source_thread TEXT;             -- 哪条对话（'' = 语音那条）；NULL = 不知道
ALTER TABLE notes ADD COLUMN source_at INTEGER;              -- 主人说那句话的时间（Unix 秒）：和对话的完整记录按它对上是哪一轮
ALTER TABLE notes ADD COLUMN seen_at INTEGER;                -- 主人什么时候看过（Unix 秒）；NULL = 没看过
UPDATE notes SET seen_at = created_at;
-- 每次都带着的几条，上次看能不能合起来时是哪几条（摘要）：没变的不再问模型
CREATE TABLE note_tidies (person TEXT PRIMARY KEY, digest TEXT NOT NULL, at INTEGER NOT NULL);
CREATE INDEX notes_deleted ON notes (deleted_at) WHERE deleted_at IS NOT NULL;

-- +goose Down
DROP TABLE note_tidies;
DROP INDEX notes_deleted;
ALTER TABLE notes DROP COLUMN seen_at;
ALTER TABLE notes DROP COLUMN source_at;
ALTER TABLE notes DROP COLUMN source_thread;
ALTER TABLE notes DROP COLUMN topic;
