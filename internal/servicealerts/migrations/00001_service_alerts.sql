-- 集群里的服务说的事：每件一行，同一件再来只更新这一行。和账号在同一个库文件里，版本记在自己的表（goose_db_version_servicealerts）。
-- 时间都是 UTC 的 Unix 毫秒（同一秒里先恢复又出事的分得清先后）。title、body、url 是对方写的。旧版程序不认识这几张表，也没有收的入口。
-- +goose Up
CREATE TABLE service_alerts (
	id                INTEGER PRIMARY KEY AUTOINCREMENT,
	person            TEXT    NOT NULL,             -- 找谁
	source            TEXT    NOT NULL,             -- 来源（发令牌时定的名字）
	event_id          TEXT    NOT NULL,             -- 对方的编号
	language          TEXT    NOT NULL DEFAULT '',  -- 告诉主人的话用哪种语言
	severity          TEXT    NOT NULL,             -- critical / warning / info
	state             TEXT    NOT NULL,             -- open 还没恢复 / recovered 恢复了
	title             TEXT    NOT NULL,
	body              TEXT    NOT NULL DEFAULT '',
	url               TEXT    NOT NULL DEFAULT '',
	started_at        INTEGER NOT NULL DEFAULT 0,   -- 这一次出事的时间（对方说的）；0 = 没收到过出事的
	changed_at        INTEGER NOT NULL,             -- 最近一次变化的时间（对方说的）：比它早的不算数
	recovered_at      INTEGER NOT NULL DEFAULT 0,   -- 恢复的时间（对方说的）
	recovery_heard_at INTEGER NOT NULL DEFAULT 0,   -- 收到恢复的时间
	received_at       INTEGER NOT NULL,             -- 最近一次收到这件的时间
	occurrence        INTEGER NOT NULL DEFAULT 1,   -- 一天里第几次出这件事
	-- 告诉过他什么（只管这一次出事）
	told              TEXT    NOT NULL DEFAULT '',  -- 空 = 没有；minor / severe
	sounded           INTEGER NOT NULL DEFAULT 0,   -- 1 = 严重的那次家里出过声
	recovery_told     INTEGER NOT NULL DEFAULT 0,
	owed_since        INTEGER NOT NULL DEFAULT 0,   -- 从什么时候起有话要告诉他
	UNIQUE (person, source, event_id)
);
CREATE INDEX service_alerts_changed ON service_alerts (person, changed_at, id);
-- 告诉他的每一条：几件并成一条。话在告诉的那一刻才拼
CREATE TABLE service_messages (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	person       TEXT    NOT NULL,
	aloud        INTEGER NOT NULL,                  -- 1 = 照主人定的走法（默认说出来）；0 = 只放 App
	created_at   INTEGER NOT NULL,
	delivered_at INTEGER                            -- 告诉成了；NULL = 还没有，重启以后接着告诉
);
CREATE TABLE service_message_items (
	message_id INTEGER NOT NULL REFERENCES service_messages (id) ON DELETE CASCADE,
	alert_id   INTEGER NOT NULL REFERENCES service_alerts (id) ON DELETE CASCADE,
	occurrence INTEGER NOT NULL,
	telling    TEXT    NOT NULL,                    -- problem / worse / recovered
	PRIMARY KEY (message_id, alert_id)
);
CREATE INDEX service_message_items_alert ON service_message_items (alert_id);

-- +goose Down
DROP TABLE service_message_items;
DROP TABLE service_messages;
DROP TABLE service_alerts;
