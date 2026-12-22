-- 要办的：每件一行，重复的只存眼下这一次（打勾时按规则另建下一次）；删掉只打标记（deleted_at），可以找回。
-- 和日程、提醒、记事在同一个库文件里，版本记在自己的表（goose_db_version_todos）。时间都是 UTC 的 Unix 秒；只有日期的存那一天 00:00 UTC。
-- +goose Up
CREATE TABLE todos (
	id             INTEGER PRIMARY KEY AUTOINCREMENT,
	person         TEXT    NOT NULL,             -- 属于谁
	title          TEXT    NOT NULL,
	notes          TEXT    NOT NULL DEFAULT '',
	due_at         INTEGER,                      -- 期限；NULL = 没有
	due_date_only  INTEGER NOT NULL DEFAULT 0,   -- 1 = 期限只有日期
	rrule          TEXT    NOT NULL DEFAULT '',  -- 重复规则（RFC 5545 RRULE 一行）；空 = 不重复
	rule_start     INTEGER,                      -- 规则从哪一次数起
	rule_slot      INTEGER,                      -- 眼下这一条是规则里的哪一次（只把这一次的期限挪了的，和 due_at 不一样）
	rule_date_only INTEGER NOT NULL DEFAULT 0,   -- 1 = 规则里的每一次只有日期
	previous_id    INTEGER,                      -- 重复的：哪一条打了勾以后出来的；NULL = 主人记的
	done_at        INTEGER,                      -- 什么时候办完的；NULL = 还没办
	source         TEXT    NOT NULL DEFAULT '',  -- 从哪记的：chat 和 haro 说的 / app 在 App、网页里记的
	language       TEXT    NOT NULL DEFAULT '',  -- 记的时候的语言（催的时候按它选固定句式）
	from_outside   INTEGER NOT NULL DEFAULT 0,   -- 1 = 标题、备注是模型看得到别人写的内容（网页、邮件……）时写下的
	created_at     INTEGER NOT NULL,
	updated_at     INTEGER NOT NULL,
	deleted_at     INTEGER                       -- 软删除；NULL = 在用
);
CREATE INDEX todos_person ON todos (person, deleted_at, done_at);
CREATE INDEX todos_due ON todos (due_at) WHERE done_at IS NULL AND deleted_at IS NULL;
CREATE INDEX todos_previous ON todos (previous_id) WHERE previous_id IS NOT NULL;
-- 哪一次催过了谁：重启以后不重复说。只留最近几天的
CREATE TABLE todo_nags (
	person    TEXT    NOT NULL,
	nag_at    INTEGER NOT NULL, -- 哪一次（定好的那个时刻）
	spoken_at INTEGER NOT NULL,
	PRIMARY KEY (person, nag_at)
);

-- +goose Down
DROP TABLE todo_nags;
DROP TABLE todos;
