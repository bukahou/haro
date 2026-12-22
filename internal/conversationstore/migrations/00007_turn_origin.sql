-- 每一轮记下从哪来（via：terminal = 家里的终端，app = App、网页里打的；空 = 开始记之前的）、是哪台终端（没配对的终端没有编号）。
-- 待确认操作的编号接着数、跟着对话存（原来只在内存里数，重启从头来，会和历史里旧卡片的编号撞上）：
-- 每次操作都来自一次工具调用，从工具调用的编号起数就不会和以前用过的重复。
-- +goose Up
ALTER TABLE conversations ADD COLUMN action_count INTEGER NOT NULL DEFAULT 0;
UPDATE conversations SET action_count = tool_call_count;
ALTER TABLE turns ADD COLUMN via TEXT NOT NULL DEFAULT '';
ALTER TABLE turns ADD COLUMN terminal_id TEXT NOT NULL DEFAULT '';
ALTER TABLE transcript ADD COLUMN via TEXT NOT NULL DEFAULT '';
ALTER TABLE transcript ADD COLUMN terminal_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE transcript DROP COLUMN terminal_id;
ALTER TABLE transcript DROP COLUMN via;
ALTER TABLE turns DROP COLUMN terminal_id;
ALTER TABLE turns DROP COLUMN via;
ALTER TABLE conversations DROP COLUMN action_count;
