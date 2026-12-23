package speech

import (
	"regexp"
	"strings"
)

// numberWithCommas 是连着写的数字和逗号；groupedNumber 是正好三位一个逗号的数。
var (
	numberWithCommas = regexp.MustCompile(`\d[\d,]*\d`)
	groupedNumber    = regexp.MustCompile(`^\d{1,3}(,\d{3})+$`)
)

// ungrouped 去掉数字里的千位逗号再拿去念：合成服务把逗号当停顿，「1,200」会念成「一，二百」。
func ungrouped(text string) string {
	return numberWithCommas.ReplaceAllStringFunc(text, func(number string) string {
		if !groupedNumber.MatchString(number) {
			return number
		}
		return strings.ReplaceAll(number, ",", "")
	})
}
