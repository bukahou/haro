package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/pricecatalog"
	"github.com/bukahou/haro/internal/spending"
)

// 几周不重启：重拉到的新单价马上用在记账上（已经建好的记账模型也是）；拉不到、模型不见了、差得离谱时接着用现在的。
func TestModelPricesAreRefreshed(t *testing.T) {
	catalog, status := "", http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(catalog))
	}))
	defer server.Close()
	priced := func(input float64) string {
		return fmt.Sprintf(`{"anthropic":{"models":{"m":{"cost":{"input":%v,"output":10}}}}}`, input)
	}
	for name, cache := range map[string]string{"存到本地": filepath.Join(t.TempDir(), "prices.json"), "不存": ""} {
		t.Run(name, func(t *testing.T) {
			catalog, status = priced(1), http.StatusOK
			first, _, err := pricecatalog.Load(t.Context(), server.Client(), server.URL, "anthropic", cache, []string{"m"})
			if err != nil {
				t.Fatal(err)
			}
			price, err := first.Price("m")
			if err != nil {
				t.Fatal(err)
			}
			pricing := spending.Pricing{Models: map[string]spending.TokenPrice{"m": price}, Updates: &spending.PriceUpdates{}}
			refresher := priceRefresher{client: server.Client(), url: server.URL, cache: cache, models: []string{"m"}, current: first,
				updates: pricing.Updates, logger: slog.New(slog.DiscardHandler)}
			for _, step := range []struct {
				name, catalog string
				status        int
				want          float64 // 100 万个输入 token 多少美元
			}{
				{"涨价", priced(2), 200, 2},
				{"拉不到", priced(3), 500, 2},
				{"这个模型不见了", `{"anthropic":{"models":{}}}`, 200, 2},
				{"差得离谱", priced(200), 200, 2},
				{"再涨一次", priced(3), 200, 3},
			} {
				catalog, status = step.catalog, step.status
				refresher.refresh(t.Context())
				if cost := pricing.LLMCost("m", brain.ReplyUsage{PromptTokens: 1_000_000}); cost.Micros != int64(step.want*1e6) {
					t.Errorf("%s：100 万个输入 token 应是 %v 美元，算成了 %v", step.name, step.want, cost)
				}
			}
		})
	}
}
