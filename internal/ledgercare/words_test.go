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

// 比平时多了、少了多少的短句，每种语言：这个月的说「这时候」，过完的月份不说；有没算进来的币种，写在长的那句里；一笔都没算进来的不说「差不多」。
func TestComparedShort(t *testing.T) {
	words := wordsOf(t)
	for _, c := range []struct {
		spent, usual float64
		ended        bool
		missing      []string
		want         map[string]string
	}{
		{30_700, 39_000, false, nil, map[string]string{"zh": "比平时这时候少 8,300 日元", "ja": "いつもの今ごろより8,300 円少なめ", "en": "8,300 yen less than usual by this point"}},
		{47_300, 39_000, false, []string{"EUR"}, map[string]string{"zh": "比平时这时候多 8,300 日元", "ja": "いつもの今ごろより8,300 円多め", "en": "8,300 yen more than usual by this point"}},
		{30_700, 39_000, true, nil, map[string]string{"zh": "比平时少 8,300 日元", "ja": "いつもより8,300 円少なめ", "en": "8,300 yen less than usual"}},
		{47_300, 39_000, true, nil, map[string]string{"zh": "比平时多 8,300 日元", "ja": "いつもより8,300 円多め", "en": "8,300 yen more than usual"}},
		{35_100, 39_000, false, nil, map[string]string{"zh": "和平时差不多", "ja": "いつもと同じくらい", "en": "About the same as usual"}},
		{42_900, 39_000, true, []string{"EUR"}, map[string]string{"zh": "和平时差不多", "ja": "いつもと同じくらい", "en": "About the same as usual"}},
		{0, 0, false, nil, map[string]string{"zh": "和平时差不多"}},
		{500, 0, false, nil, map[string]string{"zh": "比平时这时候多 500 日元"}},
		{0, 0, false, []string{"EUR"}, map[string]string{"zh": "EUR 没有汇率，没算进来。"}},
	} {
		found := expenses.Comparison{Ended: c.ended, Missing: c.missing, Total: expenses.Compared{Spent: money.Of(c.spent, "JPY"), Usual: money.Of(c.usual, "JPY")}}
		for language, want := range c.want {
			if got := words.ComparedShort(language, found); got != want {
				t.Errorf("%v 对 %v，过完了 %v，%s：%q，应是 %q", c.spent, c.usual, c.ended, language, got, want)
			}
		}
	}
}
