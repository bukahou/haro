-- 主人查到一半补的条件（JSON 数组，按补的先后），和来源的标题（JSON 数组，和 sources 一一对应；旧的没有）。
-- +goose Up
ALTER TABLE research_tasks ADD COLUMN conditions TEXT NOT NULL DEFAULT '[]';
ALTER TABLE research_tasks ADD COLUMN source_titles TEXT NOT NULL DEFAULT '[]';
