-- 要紧的提醒有没有人应：说完没人应，过一会儿再说一遍，再没人应标「没确认」（internal/outreach）。该再说、该标的时刻都存着，重启以后接着等。
-- 旧版不认识这些：说过的那几条照样读得出来，只是不再说第二遍、也没有「没确认」；升回来以后，停得太久的直接标没确认。
-- +goose Up
ALTER TABLE outreach ADD COLUMN important       INTEGER NOT NULL DEFAULT 0;  -- 1 = 要紧的提醒，等他应
ALTER TABLE outreach ADD COLUMN lead_seconds    INTEGER NOT NULL DEFAULT 0;  -- 这一次提醒比日程开始提前多少秒（和 due_at 一起，再说之前拿它问日历）
ALTER TABLE outreach ADD COLUMN due_at          INTEGER;                     -- 这一次提醒定的是什么时候响；NULL = 不是提醒
ALTER TABLE outreach ADD COLUMN told_how        TEXT    NOT NULL DEFAULT ''; -- 要紧的：第一遍怎么告诉的（说出来、响一声、只放 App、那时没说成）；空 = 还没告诉成
ALTER TABLE outreach ADD COLUMN again_at        INTEGER;                     -- 还没人应：什么时候再说一遍；NULL = 不用再说了
ALTER TABLE outreach ADD COLUMN give_up_at      INTEGER;                     -- 还没人应：等到什么时候标「没确认」；NULL = 不等了
ALTER TABLE outreach ADD COLUMN said_again_at   INTEGER;                     -- 第二遍是什么时候说完（响完）的
ALTER TABLE outreach ADD COLUMN unconfirmed_at  INTEGER;                     -- 什么时候标的「没确认」
ALTER TABLE outreach ADD COLUMN acknowledged_at INTEGER;                     -- 什么时候算应过了
CREATE INDEX outreach_awaiting ON outreach (give_up_at) WHERE give_up_at IS NOT NULL;
CREATE INDEX outreach_unconfirmed ON outreach (person, seq) WHERE unconfirmed_at IS NOT NULL AND acknowledged_at IS NULL;
-- 家里还没说，先在手机的通知上点了「知道了」的：那一条还没有，先记在这里，存下那一条时一起算应过。过一天就没用了，下次记的时候、下次启动时清掉
-- （旧版彻底删一个人时不认得这张表，留下的也这样清掉）。
CREATE TABLE outreach_early_answers (
	person      TEXT    NOT NULL,
	outreach_id TEXT    NOT NULL,
	at          INTEGER NOT NULL,
	PRIMARY KEY (person, outreach_id)
);

-- +goose Down
DROP TABLE outreach_early_answers;
DROP INDEX outreach_unconfirmed;
DROP INDEX outreach_awaiting;
ALTER TABLE outreach DROP COLUMN acknowledged_at;
ALTER TABLE outreach DROP COLUMN unconfirmed_at;
ALTER TABLE outreach DROP COLUMN said_again_at;
ALTER TABLE outreach DROP COLUMN give_up_at;
ALTER TABLE outreach DROP COLUMN again_at;
ALTER TABLE outreach DROP COLUMN told_how;
ALTER TABLE outreach DROP COLUMN due_at;
ALTER TABLE outreach DROP COLUMN lead_seconds;
ALTER TABLE outreach DROP COLUMN important;
