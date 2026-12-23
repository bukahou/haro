-- 记账替主人操心的那几件事：说过什么、要放进主对话的话。和账目在同一个库文件里，版本记在自己的表（goose_db_version_ledgercare）。时间都是 UTC 的 Unix 秒。
-- +goose Up
-- 说过的：同一件只说一次（哪个月的哪个分类花多了、哪张小票快到期……）
CREATE TABLE ledger_told (
	person  TEXT    NOT NULL,
	mark    TEXT    NOT NULL,
	told_at INTEGER NOT NULL,
	PRIMARY KEY (person, mark)
);
-- 要告诉他的话：和「说过了」一起存下，放进主对话以后记下；中间断了起来接着放，编号一样，主对话里不会多一条
CREATE TABLE ledger_messages (
	person       TEXT    NOT NULL,
	id           TEXT    NOT NULL, -- outreach 的编号
	text         TEXT    NOT NULL,
	from_outside INTEGER NOT NULL DEFAULT 0,
	screen       TEXT    NOT NULL,
	target       TEXT    NOT NULL DEFAULT '',
	created_at   INTEGER NOT NULL,
	delivered_at INTEGER,
	PRIMARY KEY (person, id)
);

-- +goose Down
DROP TABLE ledger_messages;
DROP TABLE ledger_told;
