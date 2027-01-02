package changeview

import (
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 固定支出多久一次写得出名字：每几个月、每月哪几号、共几次的都说得清，真说不清的才是「自定义的重复」。
func TestFixedRepeatNames(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	phrases.Now = func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }
	for rule, want := range map[string]string{
		"FREQ=MONTHLY": "每月", "FREQ=MONTHLY;BYMONTHDAY=-1": "每月最后一天", "FREQ=MONTHLY;INTERVAL=2": "每两个月", "FREQ=MONTHLY;INTERVAL=4": "每 4 个月", "FREQ=YEARLY;INTERVAL=2": "每 2 年",
		"FREQ=MONTHLY;BYMONTHDAY=15,25": "每月 15 号、25 号", "FREQ=MONTHLY;BYMONTHDAY=-1,15": "每月 15 号、最后一天", "FREQ=WEEKLY;INTERVAL=2;COUNT=5": "每两周，共 5 次", "FREQ=DAILY;INTERVAL=10": "每 10 天",
		"FREQ=WEEKLY;BYDAY=MO,TH": "每周一、四", "FREQ=MONTHLY;BYDAY=2FR": "自定义的重复", "FREQ=MONTHLY;INTERVAL=6;UNTIL=20271231": "每半年，到 2027年12月31日",
	} {
		if got := phrases.ValueText("zh", FixedRepeat(rule)); got != want {
			t.Errorf("%s 写成 %q，应是 %q", rule, got, want)
		}
	}
	if got := phrases.ValueText("en", FixedRepeat("FREQ=MONTHLY;BYMONTHDAY=15,25")); got != "monthly on day 15, day 25" {
		t.Errorf("英文：%q", got)
	}
}
