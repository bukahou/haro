package money

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

var quietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

// 金额：按 micros 存；四舍五入到这种货币的最小单位（日元没有小数，美元、人民币两位）。
func TestAmountRounding(t *testing.T) {
	for _, c := range []struct {
		amount Amount
		want   string
	}{
		{Of(120.4, "JPY"), "120"},
		{Of(0.0123, "USD"), "0.01"},
		{Of(12.345, "CNY"), "12.35"},
		{Of(3000, "JPY"), "3000"},
	} {
		if got := c.amount.Rounded(); got != c.want {
			t.Errorf("%+v：%q，应是 %q", c.amount, got, c.want)
		}
		if got := c.amount.AsShown().Decimal(); got != c.want { // 没有剩下的零头
			t.Errorf("%+v 显示出来的数：%q，应是 %q", c.amount, got, c.want)
		}
	}
	if Of(0.000_001, "USD").Micros != 1 {
		t.Error("百万分之一美元应是 1 micro")
	}
	if code, err := ParseCurrency("jpy"); err != nil || code != "JPY" {
		t.Errorf("小写也认：%q %v", code, err)
	}
	if _, err := ParseCurrency("YEN"); err == nil {
		t.Error("不是 ISO 4217 的代码应报错")
	}
}

// 合计按币种分开；同一种币种不用汇率，有别的币种时 SameCurrencyOnly 报错。
func TestSumAndSameCurrency(t *testing.T) {
	sum := Sum{}
	sum.Add(Of(100, "JPY"))
	sum.Add(Of(20, "JPY"))
	if total, err := (SameCurrencyOnly{}).Convert(sum, "JPY"); err != nil || total.Amount.Rounded() != "120" || len(total.Converted) != 0 {
		t.Errorf("同一种币种直接合计：%+v %v", total, err)
	}
	sum.Add(Of(1, "USD"))
	if _, err := (SameCurrencyOnly{}).Convert(sum, "JPY"); !errors.Is(err, ErrNoRate) {
		t.Errorf("有别的币种时应报 ErrNoRate：%v", err)
	}
	if !slices.Equal(sum.Currencies(), []string{"JPY", "USD"}) {
		t.Errorf("币种：%v", sum.Currencies())
	}
}

const ecbSample = `<?xml version="1.0" encoding="UTF-8"?>
<gesmes:Envelope xmlns:gesmes="http://www.gesmes.org/xml/2002-08-01" xmlns="http://www.ecb.int/vocabulary/2002-08-01/eurofxref">
	<gesmes:subject>Reference rates</gesmes:subject>
	<Cube>
		<Cube time='2026-11-27'>
			<Cube currency='USD' rate='1.1'/>
			<Cube currency='JPY' rate='176'/>
			<Cube currency='CNY' rate='7.7'/>
		</Cube>
	</Cube>
</gesmes:Envelope>`

func ecbServer(t *testing.T, healthy *atomic.Bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(ecbSample))
	}))
	t.Cleanup(server.Close)
	return server
}

// 拉到欧洲央行的参考汇率后按欧元交叉换算：1 美元 = 176 / 1.1 = 160 日元；换算过的币种和日期写在合计里。
func TestECBConvert(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	server := ecbServer(t, &healthy)
	rates := NewECBRates(server.URL, "", nil, server.Client(), quietLogger)
	if err := rates.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	sum := Sum{}
	sum.Add(Of(2, "USD"))
	sum.Add(Of(100, "JPY"))
	total, err := rates.Convert(sum, "JPY")
	if err != nil || total.Amount.Rounded() != "420" || !slices.Equal(total.Converted, []string{"USD"}) ||
		total.RateDate.Format("2006-01-02") != "2026-11-27" {
		t.Errorf("2 美元 + 100 日元 = 420 日元，换算的是美元：%+v %v", total, err)
	}
	cny := Sum{}
	cny.Add(Of(77, "CNY"))
	if total, err := rates.Convert(cny, "JPY"); err != nil || total.Amount.Rounded() != "1760" {
		t.Errorf("77 元 = 1760 日元：%+v %v", total, err)
	}
	unknown := Sum{}
	unknown.Add(Of(1, "BRL"))
	if _, err := rates.Convert(unknown, "JPY"); !errors.Is(err, ErrNoRate) {
		t.Errorf("没有汇率的币种应报 ErrNoRate：%v", err)
	}
}

// 拉不到时用上次存的；都没有就起不来（不按猜的汇率判断上限）。
func TestECBFallsBackToSavedCopy(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	server := ecbServer(t, &healthy)
	cache := filepath.Join(t.TempDir(), "data", "rates.json")
	if err := NewECBRates(server.URL, cache, nil, server.Client(), quietLogger).Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	healthy.Store(false)
	rates := NewECBRates(server.URL, cache, nil, server.Client(), quietLogger)
	if err := rates.Load(context.Background()); err != nil || rates.Table().PerEUR["JPY"] != 176 {
		t.Errorf("拉不到时应用存的那份：%v", err)
	}
	if err := NewECBRates(server.URL, "", nil, server.Client(), quietLogger).Load(context.Background()); err == nil {
		t.Error("拉不到、也没有存的那份：应起不来")
	}
}

// 认不出的格式报错，不把半份数据当汇率用。
func TestParseECBRejectsGarbage(t *testing.T) {
	for _, body := range []string{"<html>maintenance</html>", "<Envelope><Cube></Cube></Envelope>",
		"<Envelope><Cube><Cube time='2026-11-27'><Cube currency='XX' rate='1'/></Cube></Cube></Envelope>"} {
		if _, err := parseECB(strings.NewReader(body)); err == nil {
			t.Errorf("应报错：%s", body)
		}
	}
}

// 十进制写法精确地变成金额；分数、科学计数、超过精度的、币种不对的报错。
func TestParseAmount(t *testing.T) {
	for text, want := range map[string]int64{"1234.5": 1_234_500_000, "-80": -80_000_000, "0.000001": 1, " 12 ": 12_000_000} {
		if got, err := ParseAmount(text, "jpy"); err != nil || got.Micros != want || got.Currency != "JPY" {
			t.Errorf("%q：%+v %v", text, got, err)
		}
	}
	for _, bad := range []string{"1/3", "1e3", "0.0000001", "abc", ""} {
		if _, err := ParseAmount(bad, "JPY"); err == nil {
			t.Errorf("%q 应报错", bad)
		}
	}
	if _, err := ParseAmount("1", "XYZ1"); err == nil {
		t.Error("币种不对应报错")
	}
}

// 没有汇率的币种不算进合计、列在 Missing 里；能换的照常。
func TestConvertWhatCan(t *testing.T) {
	sum := Sum{"JPY": 1000 * MicrosPerUnit, "VND": 50_000 * MicrosPerUnit}
	total, err := ConvertWhatCan(SameCurrencyOnly{}, sum, "JPY")
	if err != nil || total.Amount.Micros != 1000*MicrosPerUnit || len(total.Missing) != 1 || total.Missing[0] != "VND" {
		t.Errorf("%+v %v", total, err)
	}
	if total, err := ConvertWhatCan(SameCurrencyOnly{}, Sum{"JPY": 5}, "JPY"); err != nil || total.Missing != nil {
		t.Errorf("都能换：%+v %v", total, err)
	}
}

// Decimal 和 ParseAmount 互逆：不按币种四舍五入、去掉末尾的 0。
func TestDecimal(t *testing.T) {
	for _, text := range []string{"0", "7134", "-48", "12.5", "1.234", "0.000001", "-0.5"} {
		amount, err := ParseAmount(text, "USD")
		if err != nil {
			t.Fatal(err)
		}
		if got := amount.Decimal(); got != text {
			t.Errorf("%s 写回来是 %s", text, got)
		}
	}
}

// 新的一份少了要用的币种、或写错了一位：不换、也不盖掉存的那份；少了用不着的币种照换。
func TestBadRatesAreNotAdopted(t *testing.T) {
	day := func(rates string) string {
		return `<?xml version="1.0"?><Envelope><Cube><Cube time="2026-12-21">` + rates + `</Cube></Cube></Envelope>`
	}
	const dollar = `<Cube currency="USD" rate="1.1"/>`
	body := day(dollar + `<Cube currency="JPY" rate="170"/><Cube currency="CNY" rate="7.8"/>`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer server.Close()
	cache := filepath.Join(t.TempDir(), "rates.json")
	load := func() float64 {
		t.Helper()
		rates := NewECBRates(server.URL, cache, []string{"JPY", USD}, server.Client(), quietLogger)
		if err := rates.Load(t.Context()); err != nil {
			t.Fatal(err)
		}
		return rates.Table().PerEUR["JPY"]
	}
	load()
	for name, bad := range map[string]string{"少了日元": day(dollar), "写错两位": day(dollar + `<Cube currency="JPY" rate="1.70"/>`)} {
		if body = bad; load() != 170 {
			t.Errorf("%s：应接着用上一份", name)
		}
	}
	if body = day(dollar + `<Cube currency="JPY" rate="175"/>`); load() != 175 {
		t.Error("少了用不着的币种，应照换")
	}
}
