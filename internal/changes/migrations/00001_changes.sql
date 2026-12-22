-- 改动记录：主人的东西（日程、提醒、记忆、账目……）每次新增、修改、删除、恢复记一条，撤销、找回靠它。和数据在同一个库文件里、
-- 同一个事务里写；几个库各有一份，结构只写在这里，版本记在自己的表（goose_db_version_changes）。里面有内容：彻底删一样东西、
-- 彻底删账号时跟着清。
-- +goose Up
CREATE TABLE changes (
	seq           INTEGER PRIMARY KEY AUTOINCREMENT, -- 记下的先后（不看时钟）
	id            TEXT    NOT NULL UNIQUE,           -- 接口里用的编号，开头是时间：几个库的合在一起按它排
	person        TEXT    NOT NULL,                  -- 属于谁；空 = 全家共用的
	actor         TEXT    NOT NULL,                  -- 谁做的；空 = 那个账号彻底删掉了
	kind          TEXT    NOT NULL,                  -- event / reminder / expense / memory
	action        TEXT    NOT NULL,                  -- created / updated / deleted / restored
	scope         TEXT    NOT NULL DEFAULT '',       -- 重复的日程动到哪：this / future / all；别的为空
	occurrence_at INTEGER,                           -- scope 是 this、future 时：哪一次（那一次的开始，Unix 秒）
	at_ms         INTEGER NOT NULL,                  -- 什么时候（Unix 毫秒）
	undoes        TEXT    NOT NULL DEFAULT '',       -- 这一条是撤销（或找回）哪一条；空 = 平常的改动
	extra         TEXT    NOT NULL DEFAULT ''        -- 当时一起记下、以后不变的（JSON，例如和哪些日程撞了）
);
CREATE INDEX changes_person ON changes (person, id);
CREATE INDEX changes_actor ON changes (actor);
-- 一次改动动到的几条：每条改前、改后的样子（JSON，由存它的模块定）；NULL = 那时没有这一条（还没建、或者删掉了）
CREATE TABLE change_items (
	change_id    TEXT    NOT NULL,
	position     INTEGER NOT NULL,           -- 0 起；0 是主要的那一条
	item_type    TEXT    NOT NULL,           -- 是哪一种东西（event / note / expense）
	item_id      TEXT    NOT NULL,
	before_state TEXT,
	after_state  TEXT,
	cleared      INTEGER NOT NULL DEFAULT 0, -- 1 = 这一条已经彻底删掉，内容跟着清掉了
	PRIMARY KEY (change_id, position)
);
CREATE INDEX change_items_item ON change_items (item_type, item_id);

-- +goose Down
DROP TABLE change_items;
DROP TABLE changes;
