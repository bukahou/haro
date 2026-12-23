-- haro 来找主人的消息：每找一次一条，对着主对话里的一轮。说的话只在那一轮里，这里不另存。
-- 旧版不认识这张表：那几轮照样存、照样读得出来，只是不知道是来找他的；它写的（说出来的提醒）没有记录。旧版彻底删一个人的数据时，
-- 记录跟着那一轮一起没（外键）。
-- +goose Up
CREATE TABLE outreach (
	person      TEXT    NOT NULL,
	outreach_id TEXT    NOT NULL, -- 同一次找他总是同一个编号：再说一遍、重启以后再来一次，都还是这一条
	kind        TEXT    NOT NULL, -- 哪一类（提醒、到期没办、调查查完了）
	seq         INTEGER NOT NULL, -- 哪一轮（transcript.seq）
	screen      TEXT    NOT NULL, -- 点开去哪一页
	target_id   TEXT    NOT NULL DEFAULT '', -- 那一页上的哪一件；空 = 就是那一页
	occurrence_start INTEGER,     -- 说的是那条日程的哪一次（那一次的开始，Unix 秒）；NULL = 不是日程（很早以前没有日程的提醒也是）
	at          INTEGER NOT NULL, -- 什么时候找的（Unix 秒）
	seen_at     INTEGER,          -- 什么时候看的；NULL = 还没看过
	PRIMARY KEY (person, outreach_id),
	FOREIGN KEY (person, seq) REFERENCES transcript (person, seq) ON DELETE CASCADE
);
CREATE UNIQUE INDEX outreach_seq ON outreach (person, seq);
CREATE INDEX outreach_unseen ON outreach (person, seq) WHERE seen_at IS NULL;

-- +goose Down
DROP TABLE outreach;
