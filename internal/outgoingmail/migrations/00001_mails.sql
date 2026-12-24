-- 替主人发的邮件：一封一行（到哪一步了、什么时候作废、发得怎样），每改一次多一版。和连接器在同一个库文件里，版本记在自己的表。
-- 时间都是 UTC 的 Unix 秒。内容是主人的邮件：删掉时马上没有，只留发过的那一行用来数一天发了几封。
-- +goose Up
CREATE TABLE mails (
	id           TEXT    PRIMARY KEY,
	person       TEXT    NOT NULL,
	thread       TEXT    NOT NULL DEFAULT '', -- 在哪条对话里写的；空 = 语音那条
	origin       TEXT    NOT NULL,            -- asked 主人当面说的 / prepared 后台准备的
	version      INTEGER NOT NULL,            -- 现在是第几版（从 1 起）
	state        TEXT    NOT NULL,            -- open 等主人点 / sending 正在发 / sent 发出去了 / failed 没发成 / unknown 不知道发出去没有 / cancelled 不要了
	reason       TEXT    NOT NULL DEFAULT '', -- 没发成是为什么（outgoingmail.Reason）
	reply        TEXT    NOT NULL DEFAULT '', -- 回哪一封（JSON）；空 = 新写的
	saw_outside  INTEGER NOT NULL DEFAULT 0,  -- 1 = 写的时候模型看过别人写的内容
	proposed_at  INTEGER NOT NULL,            -- 这一版拿给主人看的时间
	expires_at   INTEGER NOT NULL,            -- 到这时没点就作废
	sending_at   INTEGER,                     -- 主人点了发送的时间；NULL = 没点过
	finished_at  INTEGER,                     -- 有结果、不要了的时间
	message_id   TEXT    NOT NULL DEFAULT '', -- 邮箱给的编号
	message_url  TEXT    NOT NULL DEFAULT '',
	deleted_at   INTEGER                      -- 主人删掉了这条记录（内容当时就没了）
);
CREATE INDEX mails_person ON mails (person, state, sending_at);
CREATE TABLE mail_versions (
	mail_id    TEXT    NOT NULL,
	version    INTEGER NOT NULL,
	author     TEXT    NOT NULL, -- haro / owner 主人在 App 里改的
	content    TEXT    NOT NULL, -- 收件人、抄送、主题、正文（JSON）
	notes      TEXT    NOT NULL, -- 要给主人标出来的（JSON）
	created_at INTEGER NOT NULL,
	PRIMARY KEY (mail_id, version)
);

-- +goose Down
DROP TABLE mail_versions;
DROP TABLE mails;
