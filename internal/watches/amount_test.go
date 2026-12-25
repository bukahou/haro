package watches

import (
	"slices"
	"testing"
)

// 只有一个数的才认：带字的、太长的、单位不在名单里的、不是币种的大写字母都不算。
func TestOnlyAmount(t *testing.T) {
	for _, text := range []string{"11,800円", "£51.77", "$1,299.00", "¥ 12,800", "1,234,567円", "3点", "85%", "-3℃", "12.5 USD", "JPY 9,800", "₩12000", "10", "12:30", "2026/12/24", "1 299,00 €"} {
		if !onlyAmount(text) {
			t.Errorf("%q 只有一个数", text)
		}
	}
	for _, text := range []string{"", "円", "有货", "残り3点", "删除3", "停掉 3 件", "11,800円（税込）", "11,800円 9,800円", "3 点 删", "EUR", "ABC 12", "12 DEL", "STOP 12", "12円円", "1,234,567,890,123円", "12\n删除", "１２円",
		"https://a.example.com/12", "12 kg", "#3"} {
		if onlyAmount(text) {
			t.Errorf("%q 不只是一个数", text)
		}
	}
}

// 价格变了的那一句不算看过别人写的内容；带字的、标题照旧算；有一个带字就算；要盯什么是照别处写的照旧算。
func TestPricesAreNotOutsideWords(t *testing.T) {
	for name, c := range map[string]struct {
		before, after string
		outside       bool
		written       bool // 要盯什么是看得到别人写的内容时写下的
	}{
		"都是价格":    {before: "12,800円", after: "11,800円"},
		"原来的带字":   {before: "12,800円（税込）", after: "11,800円", outside: true},
		"现在的带字":   {before: "没有货", after: "有货", outside: true},
		"要盯什么是抄的": {before: "12,800円", after: "11,800円", outside: true, written: true},
	} {
		d := newDesk(t, at(1, 10, 0))
		d.wants("价格", func(string) bool { return true })
		d.web.set(shop, "价格 "+c.before)
		input := pageInput("价格")
		input.FromOutside = c.written
		w := d.create("主人", input)
		d.each(w, "价格", c.after)
		if texts := d.messenger.texts(); len(texts) != 1 || d.messenger.outside[0] != c.outside {
			t.Errorf("%s：%q，算看过 %v", name, texts, d.messenger.outside)
		}
	}
	d := newDesk(t, at(1, 8, 0)) // 攒着没说的那次带字
	d.wants("价格", func(value string) bool { return value != "13,000円" })
	d.web.set(shop, "价格 12,800円")
	hourly := pageInput("低于一万告诉我")
	hourly.Every = 3600e9
	d.create("主人", hourly)
	for i, yen := range []string{"9,800円", "特价 95円", "13,000円"} {
		d.web.set(shop, "价格 "+yen)
		d.goTo(at(1, 10+2*i, 0))
	}
	d.goTo(at(2, 8, 0))
	if !slices.Equal(d.messenger.outside, []bool{false, true}) {
		t.Errorf("%q 算看过 %v", d.messenger.texts(), d.messenger.outside)
	}
}
