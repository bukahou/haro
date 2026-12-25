package brain

import (
	"fmt"
	"strings"
	"time"
)

// ClockBriefer 每轮告诉模型现在的日期和时间：不说的话，模型联网搜索时会用训练时的年份
// （实测：搜索词里写的是两年前），回答「今年」「下周」也会算错。另附一份日期对照：「大后天」「下下周三」自己推会错。一共约 400 token。
type ClockBriefer struct {
	Now func() time.Time // 测试用；nil = time.Now
}

var weekdayNames = []string{"日", "一", "二", "三", "四", "五", "六"}

// WeekdayName 是 t 那天是星期几（中文，例如「星期三」）：星期的写法只在这里定义一次。
func WeekdayName(t time.Time) string { return "星期" + weekdayNames[t.Weekday()] }

// DateText 是告诉模型的日期（例如「2026年11月17日（星期二）」）：每轮的情况说明、后台调查的任务都用这一种写法。
func DateText(t time.Time) string {
	return t.Format("2006年1月2日") + "（" + WeekdayName(t) + "）"
}

// ElapsedText 是一段时间告诉模型的说法（例如「3 小时 12 分钟」「2 天 5 小时」）。
func ElapsedText(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "不到 1 分钟"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	case d < 24*time.Hour:
		hours, minutes := int(d/time.Hour), int(d%time.Hour/time.Minute)
		if minutes == 0 {
			return fmt.Sprintf("%d 小时", hours)
		}
		return fmt.Sprintf("%d 小时 %d 分钟", hours, minutes)
	}
	days, hours := int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour)
	if hours == 0 {
		return fmt.Sprintf("%d 天", days)
	}
	return fmt.Sprintf("%d 天 %d 小时", days, hours)
}

// Brief 实现 Briefer。
func (c ClockBriefer) Brief(string) Briefing {
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	return Briefing{Lines: []string{fmt.Sprintf("现在是 %s%s。", DateText(now), now.Format("15:04")), dateTable(now)}}
}

// dateTable 是算好的日期对照：明天、后天、大后天，这周剩下的（一周从周一起）、下周、下下周每天是哪天。
// 写全年月日：不带年份的写法，模型把明年一月的记成了今年的。
func dateTable(now time.Time) string {
	year, month, today := now.Date()
	day := func(later int) time.Time { return time.Date(year, month, today+later, 0, 0, 0, 0, time.UTC) } // 只当日期用：不受夏令时影响
	date := func(later int) string { return day(later).Format(time.DateOnly) }
	monday := -(int(now.Weekday()) + 6) % 7 // 这周一离今天几天
	week := func(later int) string {
		var days []string
		for at := max(monday+7*later, 0); at < monday+7*(later+1); at++ {
			days = append(days, "周"+weekdayNames[day(at).Weekday()]+" "+date(at))
		}
		return strings.Join(days, "、")
	}
	return fmt.Sprintf("日期对照（算好的，说到哪天照这里写，不自己推）：明天 %s，后天 %s，大后天（3 天后）%s。这周：%s。下周：%s。下下周：%s。",
		date(1), date(2), date(3), week(0), week(1), week(2))
}
