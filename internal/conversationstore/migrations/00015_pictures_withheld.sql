-- 历史带图：这一轮主人发的图不再带给模型（历史里的图太多了、或者带着它们的请求被模型服务拒收过）。只有带给模型的那几轮要记
-- （完整的对话记录里照样有编号）。旧版不认识这一列：照样能存能读，它本来就不带图。
-- +goose Up
ALTER TABLE turns ADD COLUMN pictures_withheld INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE turns DROP COLUMN pictures_withheld;
