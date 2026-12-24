package spending

import (
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

// 发一份文件大约多少钱：第一句按写缓存、之后按读缓存；超过 10 万 token 单价高五倍，连别的内容多付的也算上；价格不知道的估不出来。
func TestQuoteFile(t *testing.T) {
	haiku := TokenPrice{InputUSDPerMillion: 0.1, OutputUSDPerMillion: 0.5, CacheReadUSDPerMillion: 0.01, CacheWriteUSDPerMillion: 0.125, LongCacheWriteFactor: 2,
		Tiers: []PriceTier{{AboveInputTokens: 100_000, Price: TokenPrice{InputUSDPerMillion: 0.5, OutputUSDPerMillion: 2.5, CacheReadUSDPerMillion: 0.05, CacheWriteUSDPerMillion: 0.625}}}}
	pricing := Pricing{Models: map[string]TokenPrice{"haiku": haiku}}
	guard := NewGuard(nil, Limits{Currency: money.USD}, money.SameCurrencyOnly{}, quietLogger)
	hundred := brain.FileAttachment{Kind: brain.FilePDF, Pages: 100}
	least, most := hundred.Tokens()
	if least != 306_800 || most != 456_800 {
		t.Errorf("一百页：%d–%d token", least, most)
	}
	const extra = 20_000 * (0.05 - 0.01) // 别的内容也按高一档
	for name, test := range map[string]struct {
		long         bool
		least, most  int
		first, later [2]float64 // 百万分之一美元
	}{
		"一百页":     {true, least, most, [2]float64{306_800 + extra, 456_800 + extra}, [2]float64{306_800*0.05 + extra, 456_800*0.05 + extra}},
		"缓存只留五分钟": {false, least, most, [2]float64{306_800*0.625 + extra, 456_800*0.625 + extra}, [2]float64{306_800*0.05 + extra, 456_800*0.05 + extra}},
		"几页":      {true, 10_000, 15_000, [2]float64{2_000, 3_000}, [2]float64{100, 150}},
	} {
		quote, err := guard.QuoteFile(pricing, QuotedModel{Model: "haiku", LongCache: test.long}, test.least, test.most)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			if near := func(got money.Amount, want float64) bool {
				return got.Micros >= int64(want)-2 && got.Micros <= int64(want)+2
			}; !near(quote.First[i], test.first[i]) || !near(quote.Later[i], test.later[i]) {
				t.Errorf("%s：%+v，应是 %v %v", name, quote, test.first, test.later)
			}
		}
	}
	if _, err := guard.QuoteFile(pricing, QuotedModel{Model: "别的"}, 1, 2); err == nil {
		t.Error("不知道价格的要报错")
	}
}
