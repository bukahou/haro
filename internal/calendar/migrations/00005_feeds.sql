-- 日历的订阅地址：一个人最多一个，本人打开了才有；知道地址的人都读得到。这里只存地址里那段令牌的哈希（有人来读时核对）和加密的原文
-- （本人再看一眼时用，见 internal/sealing）。旧程序不认得这张表，别的照常用；旧程序彻底删账号时删不掉这里的，留下的也读不到东西。
-- +goose Up
CREATE TABLE calendar_feeds (
	person       TEXT    PRIMARY KEY,
	token_hash   BLOB    NOT NULL UNIQUE, -- SHA-256
	sealed_token BLOB    NOT NULL,
	opened_at    INTEGER NOT NULL,        -- 现在这个地址是什么时候开的（换了新的就是换的时候）
	read_at      INTEGER                  -- 上次被读取的时间；NULL = 没读过
);

-- +goose Down
DROP TABLE calendar_feeds;
