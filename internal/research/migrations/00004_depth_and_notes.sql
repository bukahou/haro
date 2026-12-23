-- 查得多细（normal 普通、careful 仔细），服务端重启过几次，内容能不能写进日志；边查边存的资料。
-- +goose Up
ALTER TABLE research_tasks ADD COLUMN depth TEXT NOT NULL DEFAULT 'normal';
ALTER TABLE research_tasks ADD COLUMN restarts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE research_tasks ADD COLUMN private INTEGER NOT NULL DEFAULT 0;

-- 在查的调查拿到的资料，一个网址一条：服务端重启后用它写结论。
CREATE TABLE research_notes (
	id      INTEGER PRIMARY KEY AUTOINCREMENT, -- 先拿到的在前
	task_id INTEGER NOT NULL,
	address TEXT    NOT NULL,                  -- 对照用的写法（webaddress.Key）
	url     TEXT    NOT NULL,
	title   TEXT    NOT NULL DEFAULT '',
	snippet TEXT    NOT NULL DEFAULT '',
	content TEXT    NOT NULL DEFAULT '',
	UNIQUE (task_id, address)
);

-- 任务结束、删掉时资料一起清掉：写在库里，不管从哪条路结束的（包括更早的版本把它标成被中断、彻底删账号）。
-- +goose StatementBegin
CREATE TRIGGER research_notes_task_finished AFTER UPDATE OF status ON research_tasks
WHEN NEW.status NOT IN ('queued', 'running')
BEGIN
	DELETE FROM research_notes WHERE task_id = NEW.id;
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER research_notes_task_deleted AFTER DELETE ON research_tasks
BEGIN
	DELETE FROM research_notes WHERE task_id = OLD.id;
END;
-- +goose StatementEnd
