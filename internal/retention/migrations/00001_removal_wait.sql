-- 升到会彻底删的程序以后先等几天（见 retention 包）：等了多久记在要删的那个库里。结构只写在这里，版本记在自己的表。
-- 表名以 housekeeping_ 开头：程序自己记的，不算主人的数据（sqliteschema.HasData）。
-- +goose Up
CREATE TABLE housekeeping_removal_wait (
	what       TEXT    PRIMARY KEY, -- 等的是哪一批；空 = 一起加进来的几类，后来另加的一类自己一行，自己等
	started_at INTEGER NOT NULL, -- 第一次启动的时间（Unix 秒）
	counted_at INTEGER NOT NULL, -- 上次数到什么时候
	waited     INTEGER NOT NULL  -- 一共等了多少秒
);

-- +goose Down
DROP TABLE housekeeping_removal_wait;
