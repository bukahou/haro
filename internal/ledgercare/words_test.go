package ledgercare

import (
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
)

func wordsOf(t *testing.T) Words {
	t.Helper()
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	return Words{Phrases: phrases}
}

// 合计旁边写的那句，每种语言；和合计说的是同一件事：没有合计时不说「另有」。
func TestMonthlyRest(t *testing.T) {
	words := wordsOf(t)
	yen, dollars := money.Of(92000, "JPY"), money.Of(20, "USD")
	known := expenses.MonthlyFixed{Sum: money.Sum{"JPY": yen.Micros}, Total: money.Total{Amount: yen}, Counted: 3}
	partly := expenses.MonthlyFixed{Sum: money.Sum{"JPY": yen.Micros, "USD": dollars.Micros}, Total: money.Total{Amount: yen, Missing: []string{"USD"}}, Counted: 4}
	lost := expenses.MonthlyFixed{Sum: money.Sum{"USD": dollars.Micros}, Total: money.Total{Amount: money.Of(0, "JPY"), Missing: []string{"USD"}}, Counted: 1}
	varying := func(monthly expenses.MonthlyFixed) expenses.MonthlyFixed { monthly.Varying = 2; return monthly }
	for _, c := range []struct {
		name    string
		monthly expenses.MonthlyFixed
		known   bool
		want    map[string]string
	}{
		{"都算进来了", known, true, map[string]string{"zh": "", "ja": "", "en": ""}},
		{"另有两项", varying(known), true, map[string]string{"zh": "另有 2 项每次不一样", "ja": "ほかに毎回変わるものが2件", "en": "Plus 2 that vary each time"}},
		{"有没汇率的", partly, true, map[string]string{"zh": "USD 没有汇率，没算进来。"}},
		{"两样都有", varying(partly), true, map[string]string{"zh": "另有 2 项每次不一样\nUSD 没有汇率，没算进来。"}},
		{"全没汇率", lost, false, map[string]string{"zh": "USD 没有汇率，没算进来。"}},
		{"全没汇率，还有不一样的", varying(lost), false, map[string]string{"zh": "2 项每次不一样\nUSD 没有汇率，没算进来。"}},
		{"全是每次不一样的", varying(expenses.MonthlyFixed{}), false, map[string]string{"zh": "2 项每次不一样", "ja": "毎回変わるものが2件", "en": "2 that vary each time"}},
		{"一条都没有", expenses.MonthlyFixed{}, false, map[string]string{"zh": ""}},
	} {
		if c.monthly.Known() != c.known {
			t.Errorf("%s：说不说得出合计：%v", c.name, !c.known)
		}
		for language, want := range c.want {
			if got := words.MonthlyRest(language, c.monthly); got != want {
				t.Errorf("%s，%s：%q，应是 %q", c.name, language, got, want)
			}
		}
	}
}

// 比平时多了、少了多少的短句，每种语言：这个月的说「这时候」，过完的月份不说；有没算进来的币种，写在长的那句里；一笔都没算进来的不说「差不多」。
func TestComparedShort(t *testing.T) {
	words := wordsOf(t)
	for _, c := range []struct {
		spent, usual float64
		ended        bool
		missing      []string
		oneSided     bool
		want         map[string]string
	}{
		{30_700, 39_000, false, nil, false, map[string]string{"zh": "比平时这时候少 8,300 日元", "ja": "いつもの今ごろより8,300 円少なめ", "en": "8,300 yen less than usual by this point"}},
		{47_300, 39_000, false, []string{"EUR"}, false, map[string]string{"zh": "比平时这时候多 8,300 日元", "ja": "いつもの今ごろより8,300 円多め", "en": "8,300 yen more than usual by this point"}},
		{30_700, 39_000, true, nil, false, map[string]string{"zh": "比平时少 8,300 日元", "ja": "いつもより8,300 円少なめ", "en": "8,300 yen less than usual"}},
		{47_300, 39_000, true, nil, false, map[string]string{"zh": "比平时多 8,300 日元", "ja": "いつもより8,300 円多め", "en": "8,300 yen more than usual"}},
		{35_100, 39_000, false, nil, false, map[string]string{"zh": "和平时差不多", "ja": "いつもと同じくらい", "en": "About the same as usual"}},
		{42_900, 39_000, true, []string{"EUR"}, false, map[string]string{"zh": "和平时差不多", "ja": "いつもと同じくらい", "en": "About the same as usual"}},
		{0, 0, false, nil, false, map[string]string{"zh": "和平时差不多"}},
		{500, 0, false, nil, false, map[string]string{"zh": "比平时这时候多 500 日元"}},
		{0, 0, false, []string{"EUR"}, true, map[string]string{"zh": "EUR 没有汇率，没算进来。"}},
		{0, 39_000, false, []string{"EUR"}, true, map[string]string{"zh": "EUR 没有汇率，没算进来。"}},
		{1_000, 0, true, []string{"EUR"}, true, map[string]string{"zh": "EUR 没有汇率，没算进来。"}},
	} {
		found := expenses.Comparison{Ended: c.ended, Missing: c.missing, OneSided: c.oneSided, Total: expenses.Compared{Spent: money.Of(c.spent, "JPY"), Usual: money.Of(c.usual, "JPY")}}
		for language, want := range c.want {
			if got := words.ComparedShort(language, found); got != want {
				t.Errorf("%v 对 %v，过完了 %v，%s：%q，应是 %q", c.spent, c.usual, c.ended, language, got, want)
			}
		}
	}
}
