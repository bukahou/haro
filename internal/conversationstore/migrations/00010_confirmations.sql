-- 等主人确认的操作：服务端重启以后还在，App 的确认卡片靠它知道动哪几条、现在怎样。编号只在一条对话里不重复。
-- 时间是 UTC 的 Unix 毫秒。arguments、items 里是主人的内容：处理完（或过期）30 天后清成 NULL，只剩结果（PruneConfirmations）；
-- 删对话时还在等的作废，彻底删账号时整行删掉。旧版不认识这张表：不写也不读，这期间等着的到时候算过期。
-- +goose Up
CREATE TABLE confirmations (
	person      TEXT    NOT NULL,
	thread      TEXT    NOT NULL,             -- 哪条对话（'' = 语音那条）
	action_id   TEXT    NOT NULL,             -- act_1、act_2……
	source      TEXT    NOT NULL,             -- 在哪提出的：terminal / app
	terminal_id TEXT    NOT NULL DEFAULT '',  -- 哪台终端
	tool        TEXT    NOT NULL,
	arguments   TEXT,                         -- 当初的参数（JSON），执行用的就是它
	items       TEXT,                         -- 要动的几条（JSON，brain.ActionItem）
	app_only    INTEGER NOT NULL DEFAULT 0,   -- 1 = 只能在 App 里点，家里说的不算
	asked       INTEGER NOT NULL DEFAULT 0,   -- 1 = 问过主人了（家里：问话说完了）
	proposed_at INTEGER NOT NULL,
	expires_at  INTEGER NOT NULL,
	state       TEXT    NOT NULL,             -- open / confirmed / cancelled / expired / failed（open 过了 expires_at 就算过期）
	reason      TEXT    NOT NULL DEFAULT '',  -- 为什么成了这样（brain.ConfirmationReason）
	decided_at  INTEGER,                      -- 确认、取消、作废的时间
	finished_at INTEGER,                      -- 执行完的时间；confirmed 而这里是 NULL = 正在执行
	PRIMARY KEY (person, thread, action_id)
);
CREATE INDEX confirmations_person_state ON confirmations (person, state, proposed_at);

-- +goose Down
DROP TABLE confirmations;
