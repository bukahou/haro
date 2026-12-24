-- 自己注销账号、导出全部数据。
-- 旧版程序：自己注销的当成停用、到期彻底删（和管理员删的一样），不给撤销；做好的导出不认得，它的文件由新版清。
-- +goose Up
ALTER TABLE accounts ADD COLUMN closed_by_owner INTEGER NOT NULL DEFAULT 0;  -- 1 = 他自己注销的（到期以前能自己撤销），0 = 管理员停用、删除的
ALTER TABLE accounts ADD COLUMN closing_steps TEXT NOT NULL DEFAULT '[]';    -- 注销以后还没做完的几件（JSON）：半路停了，起来接着做
CREATE TABLE data_exports (                                                  -- 每个账号最近的一份
	account_id  TEXT    PRIMARY KEY REFERENCES accounts (id) ON DELETE CASCADE,
	id          TEXT    NOT NULL,                   -- 随机编号，也是文件名
	state       TEXT    NOT NULL,                   -- running / ready / failed / expired
	problem     TEXT    NOT NULL DEFAULT '',        -- 没做成的原因（interrupted / no_space / too_large / internal）
	language    TEXT    NOT NULL DEFAULT '',        -- 要的时候 App 用的语言
	bytes       INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL,                   -- Unix 秒
	finished_at INTEGER NOT NULL DEFAULT 0,
	expires_at  INTEGER NOT NULL DEFAULT 0          -- 到这时候文件删掉
);

-- +goose Down
DROP TABLE data_exports;
ALTER TABLE accounts DROP COLUMN closing_steps;
ALTER TABLE accounts DROP COLUMN closed_by_owner;
