-- 固定支出：到日子自动记一笔（金额固定的），或者问这次多少（每次不一样的）。日子都是家里的日子（YYYY-MM-DD），空 = 没有。
-- 旧程序不认得这几张表、这两列：照样能读能写账目，只是到日子不记；再升上来，停着的那段照日子补记。
-- +goose Up
CREATE TABLE fixed_costs (
	id             TEXT    PRIMARY KEY,
	person         TEXT    NOT NULL,
	-- 主人改得了的（记进改动记录）
	name           TEXT    NOT NULL,            -- 记账时写在店名那一项
	category       TEXT    NOT NULL DEFAULT '',
	payment_method TEXT    NOT NULL DEFAULT '',
	note           TEXT    NOT NULL DEFAULT '',
	currency       TEXT    NOT NULL,
	amount_micros  INTEGER,                     -- NULL = 每次不一样，到日子问
	rule           TEXT    NOT NULL,            -- RRULE 一行
	start_day      TEXT    NOT NULL,            -- 规则从哪天数起
	paused         INTEGER NOT NULL DEFAULT 0,
	source         TEXT    NOT NULL DEFAULT '', -- chat / app / hint
	language       TEXT    NOT NULL DEFAULT '',
	from_outside   INTEGER NOT NULL DEFAULT 0,  -- 1 = 名字、说明是模型看得到别人写的内容时写下的
	created_at     INTEGER NOT NULL,
	updated_at     INTEGER NOT NULL,
	deleted_at     INTEGER,
	-- 记到哪了（不记进改动记录）
	next_day       TEXT    NOT NULL DEFAULT '', -- 下一次是哪天；到头了的为空
	last_day       TEXT    NOT NULL DEFAULT '', -- 最近轮到的是哪天
	asking_day     TEXT    NOT NULL DEFAULT '', -- 正在问哪天的那次
	mentioned_on   TEXT    NOT NULL DEFAULT ''  -- 哪天在对话里顺便问过了
);
CREATE INDEX fixed_costs_person ON fixed_costs (person, deleted_at);
CREATE INDEX fixed_costs_next ON fixed_costs (next_day) WHERE next_day <> '' AND paused = 0 AND deleted_at IS NULL;
-- 一笔账是哪条固定支出哪一天的那次。同一条同一天的只会有一笔（删掉的也算：撤销了的不再记）
ALTER TABLE expenses ADD COLUMN fixed_cost_id TEXT NOT NULL DEFAULT '';
ALTER TABLE expenses ADD COLUMN fixed_day TEXT NOT NULL DEFAULT '';
CREATE INDEX expenses_fixed ON expenses (fixed_cost_id, fixed_day) WHERE fixed_cost_id <> '';
-- 看着像固定支出的规律：同一家店、同样金额只问一次
CREATE TABLE fixed_cost_hints (
	id             TEXT    PRIMARY KEY,
	person         TEXT    NOT NULL,
	pattern        TEXT    NOT NULL,            -- 哪家店、什么金额（expenses.patternOf）
	name           TEXT    NOT NULL,
	category       TEXT    NOT NULL DEFAULT '',
	payment_method TEXT    NOT NULL DEFAULT '',
	currency       TEXT    NOT NULL,
	amount_micros  INTEGER NOT NULL,
	days           TEXT    NOT NULL,            -- 看到的是哪几天（JSON）
	from_outside   INTEGER NOT NULL DEFAULT 0,
	answer         TEXT    NOT NULL DEFAULT '', -- accepted / dismissed；空 = 还没答
	created_at     INTEGER NOT NULL,
	UNIQUE (person, pattern)
);
-- 每个人记账的设置
CREATE TABLE expense_settings (
	person               TEXT PRIMARY KEY,
	monthly_total_micros INTEGER,               -- 每月总额；NULL = 没定
	currency             TEXT NOT NULL DEFAULT ''
);

-- +goose Down
DROP TABLE expense_settings;
DROP TABLE fixed_cost_hints;
DROP INDEX expenses_fixed;
ALTER TABLE expenses DROP COLUMN fixed_day;
ALTER TABLE expenses DROP COLUMN fixed_cost_id;
DROP TABLE fixed_costs;
