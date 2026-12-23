-- 上次用这个服务是什么时候、用的哪个工具（旧程序不认得：它用的时候不更新，有默认值）。
-- +goose Up
ALTER TABLE connectors ADD COLUMN last_used_at INTEGER;                   -- haro 上次调它的工具的时间；NULL = 没用过、升级以前用的
ALTER TABLE connectors ADD COLUMN last_used_tool TEXT NOT NULL DEFAULT ''; -- 那次是哪个工具（connector_tools.name）

-- +goose Down
ALTER TABLE connectors DROP COLUMN last_used_tool;
ALTER TABLE connectors DROP COLUMN last_used_at;
