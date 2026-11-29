-- 账目按意思找：每笔账一个向量（店名、明细的名称、说明连起来算），换了模型就重算；改过的账删掉向量、后台重算。
-- expense_id 就是 expenses.id（库没开外键检查，不写 REFERENCES，删账目时由代码一起删）
-- +goose Up
CREATE TABLE expense_vectors (
	expense_id TEXT PRIMARY KEY,
	model      TEXT NOT NULL, -- 算向量用的模型
	vector     BLOB NOT NULL  -- float32 小端（embedding.EncodeVector）
);

-- +goose Down
DROP TABLE expense_vectors;
