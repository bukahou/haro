package main

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/bukahou/haro/internal/pricecatalog"
	"github.com/bukahou/haro/internal/spending"
)

// pricesRefreshEvery：模型单价多久重拉一次。定值：厂商很少调价，一天一次够了（目录约 7 MB）
const pricesRefreshEvery = 24 * time.Hour

// priceRefresher 定时重拉模型单价，换进记账用的单价表（几周不重启时，涨价了账和上限也跟着变）。
type priceRefresher struct {
	client  *http.Client
	url     string
	cache   string   // 拉到的存在哪（空 = 不存）
	models  []string // 用到的云端模型
	current pricecatalog.Catalog
	updates *spending.PriceUpdates
	logger  *slog.Logger
}

func (r *priceRefresher) run(ctx context.Context) {
	ticker := time.NewTicker(pricesRefreshEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.refresh(ctx)
		}
	}
}

// refresh 重拉一次。拉不到的、哪个模型取不到价或和现在的差得离谱的，接着用现在的（取舍和启动时一样，见 pricecatalog）。
func (r *priceRefresher) refresh(ctx context.Context) {
	catalog, report := r.current.Reload(ctx, r.client, r.url, r.cache, r.models)
	if report.FetchErr != nil {
		r.logger.Warn("模型价格目录重拉失败：接着用现在这份", "err", report.FetchErr, "fetched_at", r.current.FetchedAt)
		return
	}
	if report.SaveErr != nil {
		r.logger.Warn("模型价格目录拉到了，但没存到本地", "err", report.SaveErr, "cache", r.cache)
	}
	for model, why := range report.Kept {
		r.logger.Warn("模型价格目录里这个模型的价用不了：接着用现在的", "model", model, "err", why)
	}
	for _, model := range r.models {
		price, err := catalog.Price(model)
		if err != nil { // 现在用着的一定取得到价，取不到的已经换成现在的
			r.logger.Error("模型单价取不到：接着用现在的", "model", model, "err", err)
			continue
		}
		if old, err := r.current.Price(model); err == nil && !old.Equal(price) {
			r.logger.Info("模型单价变了", "model", model, "input", price.InputUSDPerMillion, "output", price.OutputUSDPerMillion,
				"old_input", old.InputUSDPerMillion, "old_output", old.OutputUSDPerMillion)
		}
		r.updates.Set(model, price)
	}
	r.current = catalog
}
