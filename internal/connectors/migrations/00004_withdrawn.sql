-- 收回了、还没能请对方作废的授权（注销账号时）：haro 这边已经不用了，隔一阵再请一次，作废成了就删掉。
-- 旧版程序不认得它：不再试，彻底删账号时也不删（只剩加密的令牌），升回来接着试。
-- +goose Up
CREATE TABLE withdrawn_grants (
	connector_id TEXT    PRIMARY KEY,
	person       TEXT    NOT NULL,
	preset       TEXT    NOT NULL DEFAULT '',
	name         TEXT    NOT NULL,                -- 服务叫什么（告诉主人是哪一个）
	auth         TEXT    NOT NULL,                -- 同 connectors.auth
	token        BLOB    NOT NULL,                -- 同 connectors.token
	withdrawn_at INTEGER NOT NULL
);

-- +goose Down
DROP TABLE withdrawn_grants;
