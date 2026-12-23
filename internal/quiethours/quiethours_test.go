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

// 临时安静：和每天的那一段一样算；两段重叠、接着的算到都结束了为止；定之前、过了以后不算。
func TestSilence(t *testing.T) {
	tokyo := time.FixedZone("JST", 9*3600)
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, tokyo) }
	night := Hours{Start: 23 * time.Hour, End: 7 * time.Hour, Location: tokyo}
	with := func(hours Hours, from, until time.Time) Hours {
		hours.Silence = Silence{From: from.UTC(), Until: until.UTC()}
		return hours
	}
	for _, c := range []struct {
		label    string
		hours    Hours
		at, ends time.Time
	}{
		{"定之前", with(night, at(23, 14, 0), at(23, 16, 0)), at(23, 13, 59), time.Time{}},
		{"这段时间里", with(night, at(23, 14, 0), at(23, 16, 0)), at(23, 14, 0), at(23, 16, 0)},
		{"到点就恢复", with(night, at(23, 14, 0), at(23, 16, 0)), at(23, 16, 0), time.Time{}},
		{"没有每天那一段", with(Hours{Location: tokyo}, at(23, 14, 0), at(23, 16, 0)), at(23, 15, 0), at(23, 16, 0)},
		{"接到夜里", with(night, at(23, 20, 0), at(23, 23, 30)), at(23, 21, 0), at(24, 7, 0)},
		{"比夜里晚结束", with(night, at(23, 20, 0), at(24, 9, 0)), at(24, 3, 0), at(24, 9, 0)},
		{"夜里的那段先开始", with(night, at(24, 6, 0), at(24, 9, 0)), at(24, 1, 0), at(24, 9, 0)},
		{"比夜里早结束", with(night, at(23, 20, 0), at(24, 5, 0)), at(24, 3, 0), at(24, 7, 0)},
		{"过了以后每天的照旧", with(night, at(23, 14, 0), at(23, 16, 0)), at(23, 23, 0), at(24, 7, 0)},
	} {
		quiet, ends := c.hours.At(c.at)
		if quiet != !c.ends.IsZero() || !ends.Equal(c.ends) || (quiet && ends.Location() != tokyo) {
			t.Errorf("%s：%v %v，应是 %v", c.label, quiet, ends, c.ends)
		}
	}
}

// 换夏令时、换回来的那天，结束的钟点没有、有两次：照样算得出来（不会一直算下去）。
func TestDaylightSaving(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range []time.Time{time.Date(2027, 3, 14, 5, 0, 0, 0, time.UTC), time.Date(2027, 11, 7, 4, 0, 0, 0, time.UTC)} {
		for _, end := range []time.Duration{90 * time.Minute, 150 * time.Minute} {
			hours := Hours{Start: 23 * time.Hour, End: end, Location: newYork, Silence: Silence{From: day, Until: day.Add(100 * time.Minute)}}
			for at := day; at.Before(day.Add(4 * time.Hour)); at = at.Add(10 * time.Minute) {
				if quiet, ends := hours.At(at); quiet && ends.IsZero() {
					t.Errorf("%v：%v", at.In(newYork), ends)
				}
			}
		}
	}
}
