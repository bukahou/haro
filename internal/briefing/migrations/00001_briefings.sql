-- 早晚的简报：哪天的哪一份出过了（没有要说的也记，不反复看），和每天最近一次查到的天气（和前一天比冷热用）。
-- 和日程、提醒、记事在同一个库文件里，版本记在自己的表（goose_db_version_briefing）。日期是家里时区的那一天（YYYY-MM-DD）。只留最近几天的。
-- 旧版不认识这两张表；再升回来，那天已经出过的不会再出一份。
-- +goose Up
CREATE TABLE briefings (
	person  TEXT    NOT NULL,
	day     TEXT    NOT NULL,
	edition TEXT    NOT NULL, -- morning / evening
	outcome TEXT    NOT NULL, -- empty 没有要说的 / posted 只放进主对话 / chimed 响了一声 / spoken 说出来了
	at      INTEGER NOT NULL, -- Unix 秒
	PRIMARY KEY (person, day, edition)
);
CREATE TABLE briefing_weather (
	person      TEXT    NOT NULL,
	day         TEXT    NOT NULL,
	place       TEXT    NOT NULL, -- 查的是哪里（粗略的坐标）；搬了家的不拿来比
	high        REAL,             -- 摄氏度；NULL = 来源没给
	low         REAL,
	rain_chance REAL,             -- 百分比
	rain_mm     REAL,
	fetched_at  INTEGER NOT NULL,
	PRIMARY KEY (person, day)
);

-- +goose Down
DROP TABLE briefing_weather;
DROP TABLE briefings;
