-- 动态登记的客户端记下密钥的期限；重新接入时新的授权信息先跟着这次授权存，主人同意了才换上；服务的工具太多、没列出来的记个数；
-- 模型写进参数、发给过这个服务的网站（只存摘要）：服务以后再把它们写回来时，不当成服务给的网址。
-- +goose Up
ALTER TABLE oauth_clients ADD COLUMN expires_at INTEGER;                    -- 密钥什么时候过期（Unix 秒）；空 = 不过期、或者对方没说
ALTER TABLE oauth_flows ADD COLUMN auth TEXT;                               -- 这次授权用的授权信息（同 connectors.auth）
ALTER TABLE connectors ADD COLUMN unlisted_tools INTEGER NOT NULL DEFAULT 0; -- 还有几个工具没列出来
CREATE TABLE written_hosts (
	connector_id TEXT    NOT NULL REFERENCES connectors (id) ON DELETE CASCADE,
	host         BLOB    NOT NULL,                -- 主机名的 SHA-256
	at           INTEGER NOT NULL,
	PRIMARY KEY (connector_id, host)
);

-- +goose Down
DROP TABLE written_hosts;
ALTER TABLE connectors DROP COLUMN unlisted_tools;
ALTER TABLE oauth_flows DROP COLUMN auth;
ALTER TABLE oauth_clients DROP COLUMN expires_at;
