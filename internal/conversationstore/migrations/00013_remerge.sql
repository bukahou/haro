-- 每一轮记下要不要重新并进背景记录：0 = 不用（还没并过的看 backstory_state.merged_seq）；1 = 并过以后换了回答（重新回答、接着写），
-- 下次照新的再并这一轮，别的不重来；-1 = 主人删过从这一轮来的条目，换了回答也不再并（免得删掉的又回来）。
-- 旧版不认识这一列：照样能存能读，只是不会重新并。
-- +goose Up
ALTER TABLE transcript ADD COLUMN remerge INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE transcript DROP COLUMN remerge;
