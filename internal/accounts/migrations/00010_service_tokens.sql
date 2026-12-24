-- 集群里的服务来找主人用的令牌：管理员在 App 里发，一个令牌一个来源，能随时作废。只存 SHA-256（明文只在发的那次给）。
-- 旧版程序：不认识这张表，也没有那个入口。升回来令牌接着能用。
-- +goose Up
CREATE TABLE service_tokens (
	id           TEXT    PRIMARY KEY,                -- 随机编号（列出、作废用；不是令牌）
	token_hash   BLOB    NOT NULL UNIQUE,
	name         TEXT    NOT NULL,                   -- 来源叫什么：家里念的、App 里显示的都是它，对方改不了
	language     TEXT    NOT NULL DEFAULT '',        -- 发的时候 App 用的语言：告诉主人的话照它写
	created_by   TEXT    NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
	created_at   INTEGER NOT NULL,
	last_used_at INTEGER,                            -- 最近一次拿它连进来（收没收下都算）
	revoked_at   INTEGER
);
-- 同一个来源同时只有一个能用的令牌
CREATE UNIQUE INDEX service_tokens_name ON service_tokens (lower(name)) WHERE revoked_at IS NULL;

-- +goose Down
DROP TABLE service_tokens;
