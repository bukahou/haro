package quiethours

import (
	"testing"
	"time"
)

// 23:00–7:00：23:00 算、7:00 不算，跨过半夜，说得出几点结束；按那个地方的钟点。不跨半夜的、没设的也对。
func TestAt(t *testing.T) {
	tokyo := time.FixedZone("JST", 9*3600)
	night := Hours{Start: 23 * time.Hour, End: 7 * time.Hour, Location: tokyo}
	nap := Hours{Start: 13 * time.Hour, End: 14*time.Hour + 30*time.Minute, Location: tokyo}
	at := func(day, hour, minute, second int) time.Time {
		return time.Date(2026, 12, day, hour, minute, second, 0, tokyo)
	}
	for _, c := range []struct {
		label string
		hours Hours
		at    time.Time
		ends  time.Time // 零值 = 不在安静时段里
	}{
		{"开始前一秒", night, at(22, 22, 59, 59), time.Time{}},
		{"开始那一刻", night, at(22, 23, 0, 0), at(23, 7, 0, 0)},
		{"半夜之后", night, at(23, 3, 0, 0), at(23, 7, 0, 0)},
		{"月底跨到下个月", night, at(31, 23, 30, 0), time.Date(2027, 1, 1, 7, 0, 0, 0, tokyo)},
		{"结束前一秒", night, at(23, 6, 59, 59), at(23, 7, 0, 0)},
		{"结束那一刻", night, at(23, 7, 0, 0), time.Time{}},
		{"别的时区写的同一刻", night, at(23, 3, 0, 0).UTC(), at(23, 7, 0, 0)},
		{"白天的一段", nap, at(23, 14, 29, 59), at(23, 14, 30, 0)},
		{"白天的一段结束了", nap, at(23, 14, 30, 0), time.Time{}},
		{"没设", Hours{Location: tokyo}, at(23, 3, 0, 0), time.Time{}},
	} {
		quiet, ends := c.hours.At(c.at)
		if quiet != !c.ends.IsZero() || !ends.Equal(c.ends) {
			t.Errorf("%s：%v %v，应是 %v", c.label, quiet, ends, c.ends)
		}
	}
}
