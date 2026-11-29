-- 连接器（第 22 段）：每个人自己接的外部服务（MCP）和授权。令牌、动态登记得来的客户端密钥、PKCE 的 verifier 都加密存
-- （AES-256-GCM，密钥来自 HARO_CONNECTOR_KEY，不在库里）；授权服务器的地址、客户端编号这些不是秘密，明文存。时间是 UTC 的 Unix 秒。
-- +goose Up
CREATE TABLE connectors (
	id           TEXT    PRIMARY KEY,
	person       TEXT    NOT NULL,
	preset       TEXT    NOT NULL DEFAULT '',     -- 常用服务的键；填地址加的为空
	name         TEXT    NOT NULL,                -- 服务自己报的名字（没连上过时是主机名；常用服务的显示名由接口按语言给）
	prefix       TEXT    NOT NULL,                -- 交给模型的工具名的前缀（同一个人的各不相同）
	url          TEXT    NOT NULL,                -- MCP 服务的地址
	status       TEXT    NOT NULL,                -- connected / authorization_pending / authorization_denied / authorization_expired / unreachable
	auth         TEXT    NOT NULL,                -- 授权要用的（JSON：授权服务器、端点、客户端编号、权限；没有秘密）
	token        BLOB,                            -- 加密的令牌（JSON）；还没授权时为空
	connected_at INTEGER,
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL,
	UNIQUE (person, url),
	UNIQUE (person, prefix)
);
CREATE INDEX connectors_person ON connectors (person, created_at);
-- 服务的工具（上次连上时读的）和开没开
CREATE TABLE connector_tools (
	connector_id          TEXT    NOT NULL REFERENCES connectors (id) ON DELETE CASCADE,
	position              INTEGER NOT NULL,
	name                  TEXT    NOT NULL,
	title                 TEXT    NOT NULL DEFAULT '',
	description           TEXT    NOT NULL DEFAULT '',
	read_only             INTEGER NOT NULL,
	requires_confirmation INTEGER NOT NULL,
	parameters            TEXT    NOT NULL,       -- 参数的 JSON Schema
	enabled               INTEGER NOT NULL,
	PRIMARY KEY (connector_id, name)
);
-- 动态登记（RFC 7591）得来的客户端：每个授权服务器、每个回调地址登记一次，大家共用
CREATE TABLE oauth_clients (
	issuer        TEXT    NOT NULL,
	redirect_uri  TEXT    NOT NULL,
	client_id     TEXT    NOT NULL,
	client_secret BLOB,                           -- 加密；公开客户端为空
	auth_style    INTEGER NOT NULL,               -- 换令牌时怎么带客户端凭证（golang.org/x/oauth2 的 AuthStyle）
	created_at    INTEGER NOT NULL,
	PRIMARY KEY (issuer, redirect_uri)
);
-- 进行中的授权：发出去的 state（只用一次、有时效）对应哪个连接器
CREATE TABLE oauth_flows (
	state        TEXT    PRIMARY KEY,
	connector_id TEXT    NOT NULL REFERENCES connectors (id) ON DELETE CASCADE,
	verifier     BLOB    NOT NULL,                -- 加密的 PKCE verifier
	client       TEXT    NOT NULL,                -- app / web：授权完跳回哪里
	expires_at   INTEGER NOT NULL
);
CREATE INDEX oauth_flows_expiry ON oauth_flows (expires_at);

-- +goose Down
DROP TABLE oauth_flows;
DROP TABLE oauth_clients;
DROP TABLE connector_tools;
DROP TABLE connectors;
