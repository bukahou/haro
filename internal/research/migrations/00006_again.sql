-- 再查一次：同一个问题另派一个，previous_id 指着上一次的，两个都留着；comparison 是和上一次的结论比变了什么（JSON；空 = 不是再查的，或者没比成）。
-- share_title、share_text：能发给别人的一份（去掉说到主人的地方），第一次要的时候写，之后照用；空 = 还没写过。
-- +goose Up
ALTER TABLE research_tasks ADD COLUMN previous_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE research_tasks ADD COLUMN comparison  TEXT    NOT NULL DEFAULT '';
ALTER TABLE research_tasks ADD COLUMN share_title TEXT    NOT NULL DEFAULT '';
ALTER TABLE research_tasks ADD COLUMN share_text  TEXT    NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE research_tasks DROP COLUMN share_text;
ALTER TABLE research_tasks DROP COLUMN share_title;
ALTER TABLE research_tasks DROP COLUMN comparison;
ALTER TABLE research_tasks DROP COLUMN previous_id;
