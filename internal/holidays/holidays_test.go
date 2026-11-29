package holidays

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rickar/cal/v2/jp"
)

func day(t *testing.T, text string) time.Time {
	t.Helper()
	parsed, err := time.ParseInLocation(time.DateOnly, text, time.Local)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// 日本的节假日：普通的、补休（宪法纪念日落在周日，挪到 5 月 6 日）、夹在两个节日之间的国民の休日；平日不是。
func TestJapanHolidays(t *testing.T) {
	calendar, err := ForCountry("jp")
	if err != nil {
		t.Fatal(err)
	}
	for date, want := range map[string]string{
		"2026-11-23": "Labor Thanksgiving Day",
		"2026-05-06": "Constitution Memorial Day 的补休",
		"2026-09-22": "National holiday between Respect for the Aged Day and Autumnal Equinox Day",
		"2026-11-24": "",
	} {
		name, ok := calendar.Holiday(day(t, date))
		if name != want || ok != (want != "") {
			t.Errorf("%s：%q %v，应是 %q", date, name, ok, want)
		}
	}
}

// 说明只在今天或明天是节假日时才有，两天都是时两行；平常没有。
func TestBriefOnlyOnHolidays(t *testing.T) {
	calendar, err := ForCountry("JP")
	if err != nil {
		t.Fatal(err)
	}
	for now, want := range map[string][]string{
		"2026-11-22": {"明天是节假日（JP）：Labor Thanksgiving Day。"},
		"2026-09-21": {"今天是节假日（JP）：Respect for the Aged Day。",
			"明天是节假日（JP）：National holiday between Respect for the Aged Day and Autumnal Equinox Day。"},
		"2026-11-25": nil,
	} {
		at := day(t, now).Add(10 * time.Hour)
		calendar.now = func() time.Time { return at }
		if got := calendar.Brief(""); !slices.Equal(got, want) {
			t.Errorf("%s：%q，应是 %q", now, got, want)
		}
	}
}

// 别的国家只改配置：库里有全国节假日的都登记了（例如美国的独立日、德国的统一日）。
func TestOtherCountries(t *testing.T) {
	for code, date := range map[string]string{"US": "2026-07-03", "de": "2026-10-03"} {
		calendar, err := ForCountry(code)
		if err != nil {
			t.Fatal(err)
		}
		if name, ok := calendar.Holiday(day(t, date)); !ok {
			t.Errorf("%s 的 %s 应是节假日：%q", code, date, name)
		}
	}
}

// 不支持的国家代码报错，写明支持哪些。
func TestUnknownCountry(t *testing.T) {
	if _, err := ForCountry("XX"); err == nil || !strings.Contains(err.Error(), "JP") {
		t.Errorf("不支持的代码应报错并列出支持的：%v", err)
	}
}

// 一段时间里的节假日：按日期先后，补休标出来，to 那天不算。
func TestBetween(t *testing.T) {
	calendar, err := ForCountry("JP")
	if err != nil {
		t.Fatal(err)
	}
	days := calendar.Between(day(t, "2026-05-01"), day(t, "2026-05-06"))
	var got []string
	for _, holiday := range days {
		got = append(got, holiday.Date.Format(time.DateOnly))
	}
	if strings.Join(got, ",") != "2026-05-03,2026-05-04,2026-05-05" {
		t.Errorf("五月头几天（到 5 日为止，不含 6 日）：%v", got)
	}
	if days := calendar.Between(day(t, "2026-05-06"), day(t, "2026-05-07")); len(days) != 1 || !days[0].Substitute ||
		days[0].Name != "Constitution Memorial Day" {
		t.Errorf("补休：%+v", days)
	}
	if days := calendar.Between(day(t, "2026-11-24"), day(t, "2026-11-24")); len(days) != 0 {
		t.Errorf("空的一段：%+v", days)
	}
}

// 日本的每个节假日都有译名的键（库里加了新节日时这里会失败：在 names.go 和 App 接口的文字里补上）；一段时间里的节假日带着键。
func TestJapanHolidaysHaveNames(t *testing.T) {
	for _, holiday := range jp.Holidays {
		if nameKeys[holiday] == "" {
			t.Errorf("日本的节假日「%s」没有译名的键", holiday.Name)
		}
	}
	calendar, err := ForCountry("JP")
	if err != nil {
		t.Fatal(err)
	}
	if days := calendar.Between(day(t, "2026-01-12"), day(t, "2026-01-13")); len(days) != 1 || days[0].NameKey != "jp.coming_of_age" {
		t.Errorf("成人の日：%+v", days)
	}
	us, err := ForCountry("US")
	if err != nil {
		t.Fatal(err)
	}
	if days := us.Between(day(t, "2026-07-04"), day(t, "2026-07-05")); len(days) != 1 || days[0].NameKey != "" || days[0].Name == "" {
		t.Errorf("没译的国家照用库里的名字：%+v", days)
	}
}
