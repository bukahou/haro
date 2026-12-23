-- 搬过来：粘贴的一段文字整理成的草稿，主人点头才存进 notes。粘贴的原文不存在这里（只在整理的时候留在内存里）。
-- 没点头的留几天就删；存进去的只留这一行（几条、是哪一次改动），草稿跟着删。旧程序不认得这两张表。
-- +goose Up
CREATE TABLE note_imports (
	id         TEXT    PRIMARY KEY,
	person     TEXT    NOT NULL,
	state      TEXT    NOT NULL,              -- sorting 正在整理 / ready 等他点头 / saved 存了 / failed 没整理成
	problem    TEXT    NOT NULL DEFAULT '',   -- failed：为什么（memoryimport.Problem）
	done       INTEGER NOT NULL DEFAULT 0,    -- 整理完几段
	parts      INTEGER NOT NULL DEFAULT 0,    -- 一共分几段
	revision   INTEGER NOT NULL DEFAULT 0,    -- 草稿改过几次
	compared   INTEGER NOT NULL DEFAULT 0,    -- 和已经记着的比对过没有
	unlisted   INTEGER NOT NULL DEFAULT 0,    -- 太多了、没列进来的几条
	withheld   TEXT    NOT NULL DEFAULT '{}', -- 没收的哪一种有几样（JSON）；只有种类，不写内容
	saved      INTEGER NOT NULL DEFAULT 0,    -- 存进去几条
	change_id  TEXT    NOT NULL DEFAULT '',   -- 存进去的是哪一次改动
	created_at INTEGER NOT NULL
);
CREATE INDEX note_imports_person ON note_imports (person, created_at);
CREATE TABLE note_import_items (
	import_id    TEXT    NOT NULL,
	position     INTEGER NOT NULL,
	person       TEXT    NOT NULL,
	text         TEXT    NOT NULL,
	topic        TEXT    NOT NULL,
	resident     INTEGER NOT NULL,
	essential    INTEGER NOT NULL,
	choice       TEXT    NOT NULL,            -- add 记上 / replace 换掉已经记着的那条 / skip 不要
	relation     TEXT    NOT NULL DEFAULT '', -- duplicate 已经记着了 / conflict 和记着的不一样；空 = 都不沾
	related_note INTEGER,                     -- 沾着的是哪条记事；NULL = 是背景、他自己写的大段里的
	related_text TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (import_id, position)
);

-- +goose Down
DROP TABLE note_import_items;
DROP TABLE note_imports;
