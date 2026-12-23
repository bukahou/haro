-- 每个账号怎么找他：安静时段、每一类走哪条路。没有这一行、某一项是 NULL = 没定过，跟着服务端的默认。旧版不认识这张表：都照服务端的默认；
-- 再升回来，原来定的还在。
-- +goose Up
CREATE TABLE outreach_settings (
	account_id  TEXT    PRIMARY KEY REFERENCES accounts (id) ON DELETE CASCADE,
	quiet_off   INTEGER,                    -- 1 = 他关掉了安静时段；NULL = 没定过（下面两项也是 NULL）
	quiet_start INTEGER,                    -- 从 0 点起多少分钟
	quiet_end   INTEGER,
	routes      TEXT    NOT NULL DEFAULT '{}', -- 哪一类 → 走哪条路（JSON）；没写的跟着默认
	updated_at  INTEGER NOT NULL            -- Unix 秒
);

-- +goose Down
DROP TABLE outreach_settings;
