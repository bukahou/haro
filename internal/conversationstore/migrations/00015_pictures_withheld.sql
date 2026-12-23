-- 历史带图。turns.pictures_withheld：这一轮主人发的图不再带给模型（历史里的图太多了、或者带着它们的请求被模型服务拒收过）；只有带给模型的
-- 那几轮要记（完整的对话记录里照样有编号）。旧版不认识这一列：照样能存能读，它本来就不带图。
-- transcript.pictures：主人这句带的全部图片（JSON，编号和宽高；空 = 没有）。和 messages 里写的一样，多存一份是给退回旧版用的：旧版只认得
-- 第一张，重写 messages 时会丢掉其余的；它不碰这一列，再升回来照这里补上。
-- +goose Up
ALTER TABLE turns ADD COLUMN pictures_withheld INTEGER NOT NULL DEFAULT 0;
ALTER TABLE transcript ADD COLUMN pictures TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE transcript DROP COLUMN pictures;
ALTER TABLE turns DROP COLUMN pictures_withheld;
