package brain

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// 现在的日期时间，和算好的日期对照：写全年月日（不带年份时，模型把明年一月的记成今年的）。一周从周一起，这周只列还没过的；按这时的时区算是哪天。
func TestClockBriefer(t *testing.T) {
	tokyo := time.FixedZone("JST", 9*60*60)
	const lead = "日期对照（算好的，说到哪天照这里写，不自己推）："
	for name, c := range map[string]struct {
		now         time.Time
		line, table string
	}{
		"跨年": {time.Date(2026, 12, 25, 10, 16, 0, 0, tokyo), "现在是 2026年12月25日（星期五）10:16。",
			lead + "明天 2026-12-26，后天 2026-12-27，大后天（3 天后）2026-12-28。这周：周五 2026-12-25、周六 2026-12-26、周日 2026-12-27。" +
				"下周：周一 2026-12-28、周二 2026-12-29、周三 2026-12-30、周四 2026-12-31、周五 2027-01-01、周六 2027-01-02、周日 2027-01-03。" +
				"下下周：周一 2027-01-04、周二 2027-01-05、周三 2027-01-06、周四 2027-01-07、周五 2027-01-08、周六 2027-01-09、周日 2027-01-10。"},
		"周日是这周最后一天，零点刚过": {time.Date(2027, 2, 28, 0, 0, 0, 0, tokyo), "现在是 2027年2月28日（星期日）00:00。",
			lead + "明天 2027-03-01，后天 2027-03-02，大后天（3 天后）2027-03-03。这周：周日 2027-02-28。" +
				"下周：周一 2027-03-01、周二 2027-03-02、周三 2027-03-03、周四 2027-03-04、周五 2027-03-05、周六 2027-03-06、周日 2027-03-07。" +
				"下下周：周一 2027-03-08、周二 2027-03-09、周三 2027-03-10、周四 2027-03-11、周五 2027-03-12、周六 2027-03-13、周日 2027-03-14。"},
	} {
		briefing := ClockBriefer{Now: func() time.Time { return c.now }}.Brief("主人")
		if briefing.Delivered != nil || !slices.Equal(briefing.Lines, []string{c.line, c.table}) {
			t.Errorf("%s：%q", name, briefing.Lines)
		}
	}
	monday := ClockBriefer{Now: func() time.Time { return time.Date(2026, 12, 21, 23, 59, 0, 0, tokyo) }}.Brief("主人").Lines[1]
	if !strings.Contains(monday, "这周：周一 2026-12-21、周二 2026-12-22、") || !strings.Contains(monday, "下周：周一 2026-12-28、") {
		t.Errorf("周一：%s", monday)
	}
	newYork, err := time.LoadLocation("America/New_York") // 拨夏令时的那天只有 23 小时
	if err != nil {
		t.Skip(err)
	}
	if spring := (ClockBriefer{Now: func() time.Time { return time.Date(2027, 3, 13, 23, 30, 0, 0, newYork) }}).Brief("主人").Lines[1]; !strings.Contains(spring, "明天 2027-03-14，后天 2027-03-15，大后天（3 天后）2027-03-16。") {
		t.Errorf("拨夏令时：%s", spring)
	}
}
