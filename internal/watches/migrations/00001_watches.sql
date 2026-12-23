-- 盯着的：每件一行，删掉只打标记（deleted_at），可以找回。和日程、提醒、要办的在同一个库文件里，版本记在自己的表（goose_db_version_watches）。
-- 时间都是 UTC 的 Unix 秒。
-- +goose Up
CREATE TABLE watches (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	person        TEXT    NOT NULL,
	-- 主人改得了的（记进改动记录）
	kind          TEXT    NOT NULL,             -- page / weather / topic / mail
	what          TEXT    NOT NULL,             -- 盯什么：主人的话
	target        TEXT    NOT NULL,             -- 盯哪里（JSON，watches.Target）
	every_seconds INTEGER NOT NULL,
	until_at      INTEGER NOT NULL,
	tell_now      INTEGER NOT NULL DEFAULT 0,   -- 1 = 有变化马上说出来
	paused        INTEGER NOT NULL DEFAULT 0,   -- 1 = 主人停的
	source        TEXT    NOT NULL DEFAULT '',  -- chat / app
	language      TEXT    NOT NULL DEFAULT '',
	from_outside  INTEGER NOT NULL DEFAULT 0,   -- 1 = what 是模型看得到别人写的内容时写下的
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	deleted_at    INTEGER,
	-- 看到哪了（不记进改动记录）
	stopped       TEXT    NOT NULL DEFAULT '',  -- 自己停下来的：expired / unreadable / blocked；空 = 没停
	stopped_at    INTEGER,
	stop_unsaid   INTEGER NOT NULL DEFAULT 0,   -- 1 = 停了还没告诉他
	held_until    INTEGER,                      -- 今天的钱用完了，到这时接着看
	next_check_at INTEGER,                      -- 停了的是 NULL
	failures      INTEGER NOT NULL DEFAULT 0,   -- 连着几次读不到
	problem       TEXT    NOT NULL DEFAULT '',  -- 最近一次没看成的原因
	memo          TEXT    NOT NULL DEFAULT '',  -- 下次拿来比的（JSON）
	value         TEXT    NOT NULL DEFAULT '',  -- 最近一次看到的（网页上的字是别人写的）
	value_at      INTEGER,
	baseline      TEXT    NOT NULL DEFAULT '',  -- 上次告诉他时的值
	told_at       INTEGER,
	unsaid_check  INTEGER NOT NULL DEFAULT 0,   -- 还没告诉他的变化是哪一次看到的；0 = 没有
	changed_check INTEGER NOT NULL DEFAULT 0    -- 最近一次有变化的是哪一次
);
CREATE INDEX watches_person ON watches (person, deleted_at);
CREATE INDEX watches_next ON watches (next_check_at) WHERE next_check_at IS NOT NULL AND deleted_at IS NULL;
-- 每次看到了什么。没变化的只留最近的一些（watches.keptPlain），第一次和有变化的一直留到那一件彻底删掉
CREATE TABLE watch_checks (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	watch_id INTEGER NOT NULL,
	at       INTEGER NOT NULL,
	value    TEXT    NOT NULL DEFAULT '',
	previous TEXT    NOT NULL DEFAULT '',
	change   TEXT    NOT NULL DEFAULT '',   -- 哪种变化；空 = 没变
	wanted   INTEGER NOT NULL DEFAULT 0,    -- 1 = 是他要的那种
	note     TEXT    NOT NULL DEFAULT '',   -- 模型写的一句
	evidence TEXT    NOT NULL DEFAULT '',   -- 页面上的那一行
	url      TEXT    NOT NULL DEFAULT '',
	problem  TEXT    NOT NULL DEFAULT '',   -- 没看成的原因
	is_first INTEGER NOT NULL DEFAULT 0,    -- 1 = 第一次看到
	told_with INTEGER NOT NULL DEFAULT 0    -- 哪一次告诉他时说的（那次说到哪一条为止）；0 = 没告诉过
);
CREATE INDEX watch_checks_watch ON watch_checks (watch_id, id);

-- +goose Down
DROP TABLE watch_checks;
DROP TABLE watches;
