package holidays

import (
	"slices"

	"github.com/rickar/cal/v2"
	"github.com/rickar/cal/v2/jp"
)

// 节假日库每个节日只有一个名字（日本的是英文），不能按界面语言给。haro 自己给要显示的国家译名：按节假日本身对应
// （库里的那个定义），不按名字的文字去比对；各语言的名字写在 App 接口的文字里（holiday.<键>）。没译的照用库里的名字。
// 先只有日本（用户 2026-11-29 定）。库里给日本加了新节日时 TestJapanHolidaysHaveNames 会提醒补上。

// nameKeys 是有译名的节假日 → 键。
var nameKeys = map[*cal.Holiday]string{
	jp.NewYear:                 "jp.new_year",
	jp.ComingOfAgeDay:          "jp.coming_of_age",
	jp.NationalFoundationDay:   "jp.national_foundation",
	jp.TheEmperorsBirthday:     "jp.emperors_birthday",
	jp.VernalEquinoxDay:        "jp.vernal_equinox",
	jp.ShowaDay:                "jp.showa",
	jp.ConstitutionMemorialDay: "jp.constitution_memorial",
	jp.GreeneryDay:             "jp.greenery",
	jp.ChildrensDay:            "jp.childrens",
	jp.MarineDay:               "jp.marine",
	jp.MountainDay:             "jp.mountain",
	jp.RespectForTheAgedDay:    "jp.respect_for_the_aged",
	jp.AutumnalEquinoxDay:      "jp.autumnal_equinox",
	jp.SportsDay:               "jp.sports",
	jp.CultureDay:              "jp.culture",
	jp.LaborThanksgivingDay:    "jp.labor_thanksgiving",
	// 夹在两个节日之间的休息日（国民の休日）都叫同一个名字
	jp.NationalHolidayBetweenRespectForTheAgedDayAndAutumnalEquinoxDay:              "jp.national_holiday",
	jp.NationalHolidayBetweenShowaDayAndNewEmperorEnthronementDay:                   "jp.national_holiday",
	jp.NationalHolidayBetweenTheNewEmperorEnthronementDayAndConstitutionMemorialDay: "jp.national_holiday",
	jp.TheNewEmperorEnthronementDay:                                                 "jp.enthronement_day",
	jp.TheNewEmperorEnthronementCeremony:                                            "jp.enthronement_ceremony",
}

// NameKeys 是有译名的节假日的键（排好序、不重复）：App 接口的文字里每种语言都要有 holiday.<键>。
func NameKeys() []string {
	var keys []string
	for _, key := range nameKeys {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}
