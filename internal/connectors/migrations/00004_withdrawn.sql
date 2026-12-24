-- 收回了、还没能请对方作废的授权（注销账号时）：haro 这边已经不用了，隔一阵再请一次，作废成了就删掉。一个连接器可以有几份（重新接入以后又收回一次）。
-- 旧版程序不认得它：不再试，彻底删账号时也不删（只剩加密的令牌），升回来接着试。
-- +goose Up
CREATE TABLE withdrawn_grants (
	id           INTEGER PRIMARY KEY,
	connector_id TEXT    NOT NULL,                -- 解密要用；连接器可能已经删了
	person       TEXT    NOT NULL,
	preset       TEXT    NOT NULL DEFAULT '',
	name         TEXT    NOT NULL,                -- 服务叫什么（告诉主人是哪一个）
	auth         TEXT    NOT NULL,                -- 同 connectors.auth
	token        BLOB    NOT NULL,                -- 同 connectors.token
	withdrawn_at INTEGER NOT NULL                 -- Unix 毫秒（和 connectors.authorized_at 比先后）
);
ALTER TABLE connectors ADD COLUMN authorized_at INTEGER; -- 现在这份令牌是主人什么时候同意的（Unix 毫秒）；NULL = 升级以前接的

-- +goose Down
ALTER TABLE connectors DROP COLUMN authorized_at;
DROP TABLE withdrawn_grants;
