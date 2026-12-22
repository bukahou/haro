-- 每一轮记下它的工具结果还带不带给模型：带着它们的请求被模型服务拒收过、去掉就收了的，以后都不带。只有带给模型的那几轮要记
-- （完整的对话记录里照样有全文，不记）。旧版不认识这一列：照样能存能读，只是忘了记着的，下一次又先被拒一次。
-- +goose Up
ALTER TABLE turns ADD COLUMN results_withheld INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE turns DROP COLUMN results_withheld;
