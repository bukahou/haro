-- 重新回答、接着写：一轮现在的回答照旧在 turns、transcript 里，换掉的回答各存一行在 turn_versions（只给主人翻看，不带给模型、搜不到）。
-- 每一轮多记：现在这份回答是什么时候定下的（answered_at，UTC 的 Unix 毫秒；NULL = 没换过，和这一轮同时）、花了多少（cost_micros + 币种；
-- NULL = 不知道，开始记之前的、旧版写的）、接着写过几次（continued）。
-- 旧版不认识这些：照样能存能读；它彻底删账号时删 transcript 的行，旧版本跟着删（外键级联）。
-- +goose Up
ALTER TABLE turns ADD COLUMN answered_at INTEGER;
ALTER TABLE turns ADD COLUMN cost_micros INTEGER;
ALTER TABLE turns ADD COLUMN cost_currency TEXT NOT NULL DEFAULT '';
ALTER TABLE turns ADD COLUMN continued INTEGER NOT NULL DEFAULT 0;
ALTER TABLE transcript ADD COLUMN answered_at INTEGER;
ALTER TABLE transcript ADD COLUMN cost_micros INTEGER;
ALTER TABLE transcript ADD COLUMN cost_currency TEXT NOT NULL DEFAULT '';
ALTER TABLE transcript ADD COLUMN continued INTEGER NOT NULL DEFAULT 0;
CREATE TABLE turn_versions (
	person        TEXT    NOT NULL,
	seq           INTEGER NOT NULL,             -- 哪一轮
	version       INTEGER NOT NULL,             -- 这一轮的第几份回答（1 起，旧的在前；删掉最旧的以后不重新编号）
	at            INTEGER,                      -- 这份回答是什么时候的（UTC 的 Unix 毫秒）；NULL = 不知道
	messages      TEXT    NOT NULL,             -- 那时这一轮的消息（JSON，和 transcript.messages 一样）
	ending        TEXT    NOT NULL DEFAULT '',
	outside_seen  TEXT    NOT NULL DEFAULT '',
	cost_micros   INTEGER,
	cost_currency TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (person, seq, version),
	FOREIGN KEY (person, seq) REFERENCES transcript (person, seq) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE turn_versions;
ALTER TABLE transcript DROP COLUMN continued;
ALTER TABLE transcript DROP COLUMN cost_currency;
ALTER TABLE transcript DROP COLUMN cost_micros;
ALTER TABLE transcript DROP COLUMN answered_at;
ALTER TABLE turns DROP COLUMN continued;
ALTER TABLE turns DROP COLUMN cost_currency;
ALTER TABLE turns DROP COLUMN cost_micros;
ALTER TABLE turns DROP COLUMN answered_at;
