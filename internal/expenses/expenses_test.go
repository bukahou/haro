package expenses

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"io"
	"iter"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeParser 交回固定的草稿；unreadable 时报看不清。
type fakeParser struct{ unreadable bool }

func (f fakeParser) Parse(_ context.Context, photos []Photo, _ []Category, hint Hint) (Draft, error) {
	if f.unreadable || len(photos) == 0 {
		return Draft{}, ErrUnreadable
	}
	spent := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	return Draft{Merchant: "ロピア", SpentAt: &spent, Currency: "JPY", Total: "2300", Tax: "170", Category: hint.Category,
		Items:     []DraftItem{{Name: "白菜", Amount: "198"}, {Name: "豚肉", Quantity: "2", UnitPrice: "551", Amount: "1102", TaxRate: "8"}},
		Uncertain: []string{"payment_method"}}, nil
}

// drawn 数画过几张图：每张都不一样（同样的图再交会认成重复交）。
var drawn atomic.Uint32

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	canvas := image.NewRGBA(image.Rect(0, 0, 32, 64))
	for bit, n := 0, drawn.Add(1); bit < 32; bit++ { // 一格 8×8 记一位：存成 JPEG 以后还分得开
		if n&(1<<bit) != 0 {
			draw.Draw(canvas, image.Rect(bit%4*8, bit/4*8, bit%4*8+8, bit/4*8+8), image.White, image.Point{}, draw.Src)
		}
	}
	if err := png.Encode(&out, canvas); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func newService(t *testing.T, parser Parser) (*Service, *attachments.Files) {
	t.Helper()
	store, err := OpenStore(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	files, err := attachments.OpenFiles(filepath.Join(t.TempDir(), "images"))
	if err != nil {
		t.Fatal(err)
	}
	return NewService(context.Background(), Options{Store: store, Images: files, Parser: parser, Location: time.UTC, Logger: quiet}), files
}

// handIn 主人交一笔。
func handIn(t *testing.T, service *Service, images [][]byte, hint Hint) Receipt {
	t.Helper()
	receipt, _, err := service.Upload(t.Context(), "主人", images, hint)
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func waitParsed(t *testing.T, service *Service, person, id string) Receipt {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		receipt, err := service.Receipt(context.Background(), person, id)
		if err != nil {
			t.Fatal(err)
		}
		if receipt.Status != StatusParsing {
			return receipt
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("一直在解析")
	return Receipt{}
}

// 交小票 → 后台解析成草稿 → 主人改了再确认 → 入账（带原图）；同一张不能确认两次；别人看不到；删掉以后取不到，图的文件先留着。
func TestReceiptToExpense(t *testing.T) {
	service, files := newService(t, fakeParser{})
	ctx := context.Background()
	receipt, _, err := service.Upload(ctx, "主人", [][]byte{pngBytes(t)}, Hint{Category: "groceries", Note: "周末买菜"})
	if err != nil || receipt.Status != StatusParsing {
		t.Fatalf("交小票：%+v %v", receipt, err)
	}
	parsed := waitParsed(t, service, "主人", receipt.ID)
	if parsed.Status != StatusReady || parsed.Draft.Merchant != "ロピア" || parsed.Draft.Category != "groceries" || len(parsed.Draft.Items) != 2 {
		t.Fatalf("草稿：%+v", parsed)
	}
	draft := *parsed.Draft
	draft.Total, draft.PaymentMethod = "2310", "PayPay"
	expense, err := service.Confirm(ctx, "主人", receipt.ID, draft, ConfirmOptions{})
	if err != nil || expense.Total.Micros != 2310*money.MicrosPerUnit || len(expense.Images) != 1 || expense.Items[1].UnitPrice.Micros != 551*money.MicrosPerUnit {
		t.Fatalf("入账：%+v %v", expense, err)
	}
	if _, err := service.Confirm(ctx, "主人", receipt.ID, draft, ConfirmOptions{}); !errors.Is(err, ErrState) {
		t.Errorf("确认两次：%v", err)
	}
	if _, err := service.Expense(ctx, "别人", expense.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人的：%v", err)
	}
	if _, err := service.ExpenseImage(ctx, "主人", expense.ID, ""); err != nil {
		t.Errorf("原图：%v", err)
	}
	if err := service.Delete(ctx, "主人", expense.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Expense(ctx, "主人", expense.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("删掉的账取不到：%v", err)
	}
	if _, err := service.ExpenseImage(ctx, "主人", expense.ID, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("删掉的账，图也取不到：%v", err)
	}
	if _, err := files.Read(expense.Images[0]); err != nil {
		t.Errorf("文件先留着（能撤销）：%v", err)
	}
}

// 看不清的：解析失败（原因 unreadable），不能确认；分类不对的不收。
func TestUnreadableAndValidation(t *testing.T) {
	service, _ := newService(t, fakeParser{unreadable: true})
	ctx := context.Background()
	receipt, _, err := service.Upload(ctx, "主人", [][]byte{pngBytes(t)}, Hint{})
	if err != nil {
		t.Fatal(err)
	}
	if parsed := waitParsed(t, service, "主人", receipt.ID); parsed.Status != StatusFailed || parsed.Failure != FailureUnreadable {
		t.Errorf("看不清：%+v", parsed)
	}
	if _, _, err := service.Upload(ctx, "主人", [][]byte{pngBytes(t)}, Hint{Category: "不存在"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("没有这个分类：%v", err)
	}
	if _, _, err := service.Upload(ctx, "主人", [][]byte{[]byte("不是图片")}, Hint{}); !errors.Is(err, attachments.ErrUnsupported) {
		t.Errorf("不是图片：%v", err)
	}
	spent := time.Now()
	for name, draft := range map[string]Draft{
		"没店名":   {SpentAt: &spent, Currency: "JPY", Total: "100"},
		"没时间":   {Merchant: "店", Currency: "JPY", Total: "100"},
		"合计不对":  {Merchant: "店", SpentAt: &spent, Currency: "JPY", Total: "一百"},
		"币种不对":  {Merchant: "店", SpentAt: &spent, Currency: "YEN", Total: "100"},
		"明细没名":  {Merchant: "店", SpentAt: &spent, Currency: "JPY", Total: "100", Items: []DraftItem{{Amount: "100"}}},
		"税率不是数": {Merchant: "店", SpentAt: &spent, Currency: "JPY", Total: "100", Items: []DraftItem{{Name: "a", Amount: "100", TaxRate: "八"}}},
	} {
		if _, err := service.Create(ctx, "主人", draft); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s：%v", name, err)
		}
	}
}

// 自己加的分类能用、能删；按月汇总：按币种分开、按分类和店分组、上个月的合计。
func TestCategoriesAndSummary(t *testing.T) {
	service, _ := newService(t, fakeParser{})
	ctx := context.Background()
	pets, err := service.AddCategory(ctx, "主人", "猫")
	if err != nil {
		t.Fatal(err)
	}
	if categories, _ := service.Categories(ctx, "主人"); len(categories) != len(BuiltinCategories)+1 || categories[len(categories)-1].Name != "猫" {
		t.Errorf("分类：%+v", categories)
	}
	add := func(merchant, total, currency, category string, at time.Time) {
		t.Helper()
		if _, err := service.Create(ctx, "主人", Draft{Merchant: merchant, SpentAt: &at, Currency: currency, Total: total, Category: category}); err != nil {
			t.Fatal(err)
		}
	}
	november := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	add("ロピア", "2300", "JPY", "groceries", november)
	add("ロピア", "1200", "JPY", "groceries", november.AddDate(0, 0, 1))
	add("猫砂店", "800", "JPY", pets.Key, november.AddDate(0, 0, 2))
	add("淘宝", "35.5", "CNY", "shopping", november.AddDate(0, 0, 3))
	add("ロピア", "999", "JPY", "groceries", november.AddDate(0, -1, 0))
	summary, err := service.Summarize(ctx, "主人", november, "JPY", money.SameCurrencyOnly{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Count != 4 || summary.Sum["JPY"] != 4300*money.MicrosPerUnit || summary.Sum["CNY"] != 35_500_000 ||
		summary.Previous["JPY"] != 999*money.MicrosPerUnit {
		t.Errorf("合计：%+v", summary)
	}
	if summary.Merchants[0].Key != "ロピア" || summary.Merchants[0].Count != 2 || summary.Categories[0].Key != "groceries" {
		t.Errorf("分组：%+v %+v", summary.Merchants, summary.Categories)
	}
	if list, _ := service.Expenses(ctx, "主人", Filter{From: november, To: november.AddDate(0, 1, 0), Category: pets.Key}); len(list) != 1 {
		t.Errorf("按分类列：%+v", list)
	}
	if err := service.DeleteCategory(ctx, "主人", pets.Key); err != nil {
		t.Fatal(err)
	}
}

// scriptedModel 交回一次 save_receipt。
type scriptedModel struct{ arguments map[string]any }

func (m scriptedModel) StreamReply(context.Context, brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	return func(yield func(brain.ReplyDelta, error) bool) {
		yield(brain.ReplyDelta{Stop: brain.StopCompleted, ToolCalls: []brain.ToolCall{{ID: "c", Name: saveTool, Arguments: m.arguments}}}, nil)
	}
}

// 代理用 save_receipt 交回：不是小票 → ErrUnreadable；分类不在清单里的不要；时间解不开的当成拿不准。
func TestAgentParser(t *testing.T) {
	categories := []Category{{Key: "groceries", Builtin: true}}
	parser := AgentParser{Agent: brain.Agent{Model: scriptedModel{arguments: map[string]any{"readable": false}}}}
	if _, err := parser.Parse(context.Background(), []Photo{{JPEG: []byte("jpeg")}}, categories, Hint{}); !errors.Is(err, ErrUnreadable) {
		t.Errorf("不是小票：%v", err)
	}
	parser = AgentParser{Agent: brain.Agent{Model: scriptedModel{arguments: map[string]any{"readable": true, "merchant": "店", "currency": "jpy",
		"total": "100", "category": "yachts", "spent_at": "昨天", "items": []any{map[string]any{"name": "a", "amount": "100"}}}}}}
	draft, err := parser.Parse(context.Background(), []Photo{{JPEG: []byte("jpeg")}}, categories, Hint{})
	if err != nil || draft.Category != "" || draft.Currency != "JPY" || draft.SpentAt != nil || len(draft.Uncertain) != 1 || len(draft.Items) != 1 {
		t.Errorf("草稿：%+v %v", draft, err)
	}
}

// recordingModel 交回 arguments，并记下收到的请求。
type recordingModel struct {
	arguments map[string]any
	requests  *[]brain.ChatRequest
}

func (m recordingModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	*m.requests = append(*m.requests, request)
	return scriptedModel{arguments: m.arguments}.StreamReply(ctx, request)
}

// 草稿里给主人核对的：折扣的行号（从 1 数）换成下标，指着自己、超出范围的不要；和原文一样的通俗名不要；每一行拿不准的项只留认得的、不重复；
// 含不含税照交回的；空的说明不要；建议的分类去掉空白。主人的语言写进给模型的请求。
func TestAgentParserReviewFields(t *testing.T) {
	var requests []brain.ChatRequest
	parser := AgentParser{Agent: brain.Agent{Model: recordingModel{requests: &requests, arguments: map[string]any{"readable": true,
		"merchant": "店", "currency": "JPY", "total": "111", "items_tax": "excluded", "remarks": []any{"  ", "有几行被挡住了"},
		"suggested_category": " 宠物 ",
		"items": []any{
			map[string]any{"name": "ﾊｸｻｲ", "plain_name": "ハクサイ", "amount": "159", "uncertain": []any{"name", "bogus", "name"}},
			map[string]any{"name": "割引", "amount": "-48", "discount_of": 1},
			map[string]any{"name": "割引", "amount": "-1", "discount_of": 3},
			map[string]any{"name": "トマト", "plain_name": "トマト", "amount": "1", "discount_of": 9},
		}}}}}
	draft, err := parser.Parse(context.Background(), []Photo{{JPEG: []byte("jpeg")}}, nil, Hint{Language: "ja"})
	if err != nil {
		t.Fatal(err)
	}
	items := draft.Items
	if items[0].PlainName != "ハクサイ" || !slices.Equal(items[0].Uncertain, []string{"name"}) || items[1].DiscountOf == nil ||
		*items[1].DiscountOf != 0 || items[2].DiscountOf != nil || items[3].DiscountOf != nil || items[3].PlainName != "" {
		t.Errorf("明细：%+v", items)
	}
	if draft.ItemsIncludeTax == nil || *draft.ItemsIncludeTax || !slices.Equal(draft.Remarks, []string{"有几行被挡住了"}) ||
		draft.SuggestedCategory != "宠物" {
		t.Errorf("草稿：%+v", draft)
	}
	if len(requests) != 1 || !strings.Contains(requests[0].Messages[1].Text, "主人的语言：ja") {
		t.Errorf("请求里没有主人的语言：%+v", requests)
	}
}

// blockingParser 一直解析到 release 关掉。
type blockingParser struct{ release chan struct{} }

func (p blockingParser) Parse(ctx context.Context, photos []Photo, categories []Category, hint Hint) (Draft, error) {
	select {
	case <-p.release:
	case <-ctx.Done():
		return Draft{}, ctx.Err()
	}
	return fakeParser{}.Parse(ctx, photos, categories, hint)
}

// 一个人同时在解析的最多 MaxPending 张；解析中的不能丢掉、不能确认。
func TestPendingLimit(t *testing.T) {
	parser := blockingParser{release: make(chan struct{})}
	service, _ := newService(t, parser)
	ctx := context.Background()
	var first Receipt
	for i := range MaxPending {
		receipt, _, err := service.Upload(ctx, "主人", [][]byte{pngBytes(t)}, Hint{})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = receipt
		}
	}
	if _, _, err := service.Upload(ctx, "主人", [][]byte{pngBytes(t)}, Hint{}); !errors.Is(err, ErrTooMany) {
		t.Errorf("第 %d 张：%v", MaxPending+1, err)
	}
	if _, _, err := service.Upload(ctx, "别人", [][]byte{pngBytes(t)}, Hint{}); err != nil {
		t.Errorf("别人的不受影响：%v", err)
	}
	if err := service.Discard(ctx, "主人", first.ID); !errors.Is(err, ErrState) {
		t.Errorf("解析中丢掉：%v", err)
	}
	spent := time.Now()
	if _, err := service.Confirm(ctx, "主人", first.ID, Draft{Merchant: "店", SpentAt: &spent, Currency: "JPY", Total: "1"}, ConfirmOptions{}); !errors.Is(err, ErrState) {
		t.Errorf("解析中确认：%v", err)
	}
	close(parser.release)
	waitParsed(t, service, "主人", first.ID)
}

// 两个请求同时确认同一张：只入账一笔。
func TestConfirmOnce(t *testing.T) {
	service, _ := newService(t, fakeParser{})
	ctx := context.Background()
	receipt, _, err := service.Upload(ctx, "主人", [][]byte{pngBytes(t)}, Hint{})
	if err != nil {
		t.Fatal(err)
	}
	draft := *waitParsed(t, service, "主人", receipt.ID).Draft
	results := make(chan error, 4)
	for range cap(results) {
		go func() { _, err := service.Confirm(ctx, "主人", receipt.ID, draft, ConfirmOptions{}); results <- err }()
	}
	succeeded := 0
	for range cap(results) {
		if err := <-results; err == nil {
			succeeded++
		} else if !errors.Is(err, ErrState) {
			t.Error(err)
		}
	}
	month := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if list, _ := service.Expenses(ctx, "主人", Filter{From: month, To: month.AddDate(0, 1, 0)}); succeeded != 1 || len(list) != 1 {
		t.Errorf("成功 %d 次、入账 %d 笔", succeeded, len(list))
	}
}

// 过期的小票：没确认的连原图一起删；入了账的跟着账目留着（撤销入账要用），账目彻底删了才一起删。
func TestPrune(t *testing.T) {
	now := time.Now()
	store, err := OpenStore(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	files, err := attachments.OpenFiles(filepath.Join(t.TempDir(), "images"))
	if err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	service := NewService(context.Background(), Options{Store: store, Images: files, Parser: fakeParser{}, Location: time.UTC, Logger: quiet,
		Now: func() time.Time { return clock() }})
	ctx := context.Background()
	abandoned := handIn(t, service, images(t, 1), Hint{})
	kept := handIn(t, service, images(t, 1), Hint{})
	waitParsed(t, service, "主人", abandoned.ID)
	expense, err := service.Confirm(ctx, "主人", kept.ID, *waitParsed(t, service, "主人", kept.ID).Draft, ConfirmOptions{})
	if err != nil {
		t.Fatal(err)
	}
	later := now.Add(ReceiptRetention + time.Hour)
	clock = func() time.Time { return later }
	if err := service.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Receipt(ctx, "主人", abandoned.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("没确认的小票：%v", err)
	}
	if _, err := files.Read(abandoned.Images[0]); err == nil {
		t.Error("没确认的小票的原图应删掉")
	}
	if _, err := service.Receipt(ctx, "主人", kept.ID); err != nil {
		t.Errorf("入了账的小票记录应留着：%v", err)
	}
	if _, err := service.ExpenseImage(ctx, "主人", expense.ID, ""); err != nil {
		t.Errorf("账目的原图应留着：%v", err)
	}
}

// 彻底删账号：删掉这个人的账目、小票（连原图）、自己加的分类，别人的不动。
func TestErasePerson(t *testing.T) {
	service, files := newService(t, fakeParser{})
	ctx := context.Background()
	var kept Receipt
	for _, person := range []string{"走的人", "别人"} {
		receipt, _, err := service.Upload(ctx, person, [][]byte{pngBytes(t)}, Hint{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.Confirm(ctx, person, receipt.ID, *waitParsed(t, service, person, receipt.ID).Draft, ConfirmOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := service.AddCategory(ctx, person, "猫"); err != nil {
			t.Fatal(err)
		}
		if person == "别人" {
			kept = receipt
		} else {
			defer func(image string) {
				if _, err := files.Read(image); err == nil {
					t.Error("走的人的原图应删掉")
				}
			}(receipt.Images[0])
		}
	}
	if err := service.ErasePerson(ctx, "走的人"); err != nil {
		t.Fatal(err)
	}
	month := Filter{From: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	for person, want := range map[string]int{"走的人": 0, "别人": 1} {
		if list, _ := service.Expenses(ctx, person, month); len(list) != want {
			t.Errorf("%s 的账目：%d", person, len(list))
		}
		if categories, _ := service.Categories(ctx, person); len(categories) != len(BuiltinCategories)+want {
			t.Errorf("%s 的分类：%d", person, len(categories))
		}
	}
	if _, err := files.Read(kept.Images[0]); err != nil {
		t.Errorf("别人的原图：%v", err)
	}
}

// 搜账目：店名、明细的名称、说明里含有这几个字的，不限月份，新的在前；通配符照字面比；别人的不出现。
func TestSearch(t *testing.T) {
	service, _ := newService(t, fakeParser{})
	ctx := context.Background()
	add := func(person string, draft Draft, at time.Time) Expense {
		t.Helper()
		draft.SpentAt, draft.Currency = &at, "JPY"
		expense, err := service.Create(ctx, person, draft)
		if err != nil {
			t.Fatal(err)
		}
		return expense
	}
	november := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	cleaner := add("主人", Draft{Merchant: "ヨドバシカメラ", Total: "59800", Items: []DraftItem{{Name: "ダイソン 掃除機 V12", Amount: "59800"}}},
		november.AddDate(0, -5, 0))
	gift := add("主人", Draft{Merchant: "无印良品", Total: "1500", Note: "给妈妈的掃除機配件 100%"}, november)
	_ = add("主人", Draft{Merchant: "ロピア", Total: "2300", Items: []DraftItem{{Name: "白菜", Amount: "198"}}}, november)
	_ = add("别人", Draft{Merchant: "ビックカメラ", Total: "30000", Items: []DraftItem{{Name: "掃除機", Amount: "30000"}}}, november)

	found, err := service.Search(ctx, "主人", "掃除機")
	if err != nil || len(found) != 2 || found[0].ID != gift.ID || found[1].ID != cleaner.ID {
		t.Fatalf("明细和说明里都找、不限月份、新的在前、别人的不出现：%+v %v", found, err)
	}
	if found, _ := service.Search(ctx, "主人", "ヨドバシ"); len(found) != 1 || found[0].ID != cleaner.ID {
		t.Errorf("按店名找：%+v", found)
	}
	if found, _ := service.Search(ctx, "主人", "100%"); len(found) != 1 || found[0].ID != gift.ID {
		t.Errorf("百分号照字面比：%+v", found)
	}
	if found, _ := service.Search(ctx, "主人", "_"); len(found) != 0 {
		t.Errorf("下划线照字面比：%+v", found)
	}
}

// scriptedEmbedder 是嵌入服务的替身：每段文字的向量由测试指定（不按内容自己算）；没指定的报错；down 时一律连不上。
type scriptedEmbedder struct {
	mu      sync.Mutex
	vectors map[string][]float32
	down    bool
}

func (e *scriptedEmbedder) vector(text string) ([]float32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.down {
		return nil, errors.New("嵌入服务连不上")
	}
	if vector, ok := e.vectors[text]; ok {
		return vector, nil
	}
	return nil, fmt.Errorf("测试没给「%s」的向量", text)
}

func (e *scriptedEmbedder) set(text string, vector []float32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vectors[text] = vector
}

func (e *scriptedEmbedder) EmbedQuery(_ context.Context, text string) ([]float32, error) {
	return e.vector(text)
}

func (e *scriptedEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	var vectors [][]float32
	for _, text := range texts {
		vector, err := e.vector(text)
		if err != nil {
			return nil, err
		}
		vectors = append(vectors, vector)
	}
	return vectors, nil
}

func (e *scriptedEmbedder) Model() string { return "test-embedding" }

func expenseIDs(list []Expense) []string {
	var ids []string
	for _, expense := range list {
		ids = append(ids, expense.ID)
	}
	return ids
}

// 按意思找：文字对不上（小票是日文、搜的是中文）也找得到；只找自己的；向量存在库里、重开时载入；改账后按新内容重算；
// 删掉的不再出现；嵌入服务连不上时只按文字找、不报错。
func TestSearchByMeaning(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	files, err := attachments.OpenFiles(filepath.Join(t.TempDir(), "images"))
	if err != nil {
		t.Fatal(err)
	}
	embedder := &scriptedEmbedder{vectors: map[string][]float32{"吸尘器": {1, 0.1}, "白菜": {0, 1}}}
	service := NewService(ctx, Options{Store: store, Images: files, Parser: fakeParser{}, Location: time.UTC, Logger: quiet, Embedder: embedder})
	add := func(person string, draft Draft, vector []float32) Expense {
		t.Helper()
		at := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		draft.SpentAt, draft.Currency, draft.Total = &at, "JPY", "100"
		expense, err := service.Create(ctx, person, draft)
		if err != nil {
			t.Fatal(err)
		}
		embedder.set(meaningText(expense), vector)
		return expense
	}
	cleaner := add("主人", Draft{Merchant: "ヨドバシカメラ", Items: []DraftItem{{Name: "掃除機", Amount: "100"}}}, []float32{1, 0})
	groceries := add("主人", Draft{Merchant: "ロピア", Note: "週末の買い出し"}, []float32{0, 1})
	others := add("别人", Draft{Merchant: "ビックカメラ", Items: []DraftItem{{Name: "掃除機", Amount: "100"}}}, []float32{1, 0})
	if !service.loadVectors(ctx) {
		t.Fatal("载入向量")
	}
	service.indexPending(ctx)

	found, err := service.Search(ctx, "主人", "吸尘器")
	if err != nil || !slices.Contains(expenseIDs(found), cleaner.ID) || slices.Contains(expenseIDs(found), others.ID) {
		t.Fatalf("文字对不上也按意思找到、别人的不出现：%v %v", expenseIDs(found), err)
	}

	// 重开（服务端重启）：库里的向量载入，不用重算
	reopened := NewService(ctx, Options{Store: store, Images: files, Parser: fakeParser{}, Location: time.UTC, Logger: quiet, Embedder: embedder})
	if !reopened.loadVectors(ctx) || reopened.index.Len() != 3 {
		t.Fatalf("重开时载入库里的向量：%d", reopened.index.Len())
	}
	if pending, err := store.unindexed(ctx, embedder.Model(), 10); err != nil || len(pending) != 0 {
		t.Fatalf("都算过了：%d %v", len(pending), err)
	}

	// 改账：旧向量作废（不再拿来比），按新内容重算
	updated, err := service.Update(ctx, "主人", cleaner.ID, Draft{Merchant: "ヨドバシカメラ", SpentAt: &cleaner.SpentAt, Currency: "JPY", Total: "100",
		Items: []DraftItem{{Name: "白菜", Amount: "100"}}})
	if err != nil {
		t.Fatal(err)
	}
	if found, _ := service.Search(ctx, "主人", "吸尘器"); slices.Contains(expenseIDs(found), cleaner.ID) {
		t.Errorf("改过的账不再按旧的意思找到：%v", expenseIDs(found))
	}
	embedder.set(meaningText(updated), []float32{0, 1})
	service.indexPending(ctx)
	if hits := service.byMeaning(ctx, "主人", "白菜"); len(hits) != 2 || !slices.Contains(hits, cleaner.ID) {
		t.Errorf("按新内容重算以后找得到：%v", hits)
	}

	// 删账：索引里也去掉
	if err := service.Delete(ctx, "主人", groceries.ID); err != nil {
		t.Fatal(err)
	}
	if hits := service.byMeaning(ctx, "主人", "白菜"); slices.Contains(hits, groceries.ID) {
		t.Errorf("删掉的不再出现：%v", hits)
	}

	// 嵌入服务连不上：只按文字找，不报错
	embedder.mu.Lock()
	embedder.down = true
	embedder.mu.Unlock()
	if found, err := service.Search(ctx, "主人", "ヨドバシ"); err != nil || len(found) != 1 || found[0].ID != cleaner.ID {
		t.Errorf("连不上嵌入服务时只按文字找：%v %v", expenseIDs(found), err)
	}

	// 彻底删账号：向量跟着删
	if err := service.ErasePerson(ctx, "别人"); err != nil {
		t.Fatal(err)
	}
	if vectors, _ := store.vectors(ctx, embedder.Model()); len(vectors) != 1 || vectors[0].ID != cleaner.ID {
		t.Errorf("删账号时向量跟着删：%+v", vectors)
	}
	if service.index.Len() != 1 {
		t.Errorf("索引里也去掉：%d", service.index.Len())
	}
}

// 意思相近的不混进文字上找到的（合计按后者算）。
func TestFindSeparatesRelated(t *testing.T) {
	service, _ := newService(t, fakeParser{})
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	ids := map[string]string{}
	for _, merchant := range []string{"咖啡", "房租"} {
		expense, err := service.Create(t.Context(), "主人", Draft{Merchant: merchant, Currency: "JPY", Total: "100", SpentAt: &at})
		if err != nil {
			t.Fatal(err)
		}
		ids[merchant] = expense.ID
	}
	service.embedder = sameVector{}
	for _, id := range ids {
		service.index.Put(vectorKey{"主人", id}, []float32{1, 1})
	}
	matched, related, err := service.Find(t.Context(), "主人", "咖啡", Filter{})
	if err != nil || len(matched) != 1 || matched[0].ID != ids["咖啡"] || len(related) != 1 || related[0].ID != ids["房租"] {
		t.Errorf("找到 %+v，相近 %+v，%v", matched, related, err)
	}
	if _, related, _ := service.Find(t.Context(), "主人", "咖啡", Filter{To: at}); len(related) != 0 {
		t.Errorf("相近的也要合条件：%+v", related)
	}
}

// sameVector 是把什么都算成同一个向量的嵌入服务。
type sameVector struct{}

func (sameVector) EmbedQuery(context.Context, string) ([]float32, error) { return []float32{1, 1}, nil }
func (sameVector) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1, 1}
	}
	return vectors, nil
}
func (sameVector) Model() string { return "same" }

// 分类删掉以后：用过它的账照样改得了金额，换成别的不认识的分类仍然不行；不再拿它给那家店补分类。
func TestEditAfterCategoryIsDeleted(t *testing.T) {
	service, _ := newService(t, fakeParser{})
	ctx := t.Context()
	pets, err := service.AddCategory(ctx, "主人", "宠物")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	draft := Draft{Merchant: "宠物店", Currency: "JPY", Total: "3000", SpentAt: &at, Category: pets.Key}
	expense, err := service.Create(ctx, "主人", draft)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.DeleteCategory(ctx, "主人", pets.Key); err != nil {
		t.Fatal(err)
	}
	draft.Total = "3200"
	if updated, err := service.Update(ctx, "主人", expense.ID, draft); err != nil || updated.Category != pets.Key {
		t.Errorf("只改金额：%+v %v", updated, err)
	}
	draft.Category = "没有这个"
	if _, err := service.Update(ctx, "主人", expense.ID, draft); !errors.Is(err, ErrInvalid) {
		t.Errorf("换成不认识的分类：%v", err)
	}
	if category, err := service.CategoryOfMerchant(ctx, "主人", "宠物店"); err != nil || category != "" {
		t.Errorf("删掉的分类不该拿来补：%q %v", category, err)
	}
}

// 两张图同时加到一笔账上：都在。
func TestConcurrentImagesAreAllKept(t *testing.T) {
	service, _ := newService(t, fakeParser{})
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	expense, err := service.Create(t.Context(), "主人", Draft{Merchant: "店", Currency: "JPY", Total: "1", SpentAt: &at})
	if err != nil {
		t.Fatal(err)
	}
	picture := pngBytes(t)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := service.AddExpenseImage(t.Context(), "主人", expense.ID, picture); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if saved, err := service.Expense(t.Context(), "主人", expense.ID); err != nil || len(saved.Images) != 3 {
		t.Errorf("加了 3 张，存着 %d 张（%v）", len(saved.Images), err)
	}
}

// 系统时间看着不对（PruneAfter 不为 0）：启动后先不清过期的小票、删掉的账目；平常一启动就清。
func TestPruneWaitsWhenToldTo(t *testing.T) {
	for name, after := range map[string]time.Duration{"平常": 0, "时间看着不对": time.Hour} {
		t.Run(name, func(t *testing.T) {
			store, err := OpenStore(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			files, err := attachments.OpenFiles(filepath.Join(t.TempDir(), "images"))
			if err != nil {
				t.Fatal(err)
			}
			jumped := func() time.Time { return time.Now().Add(ReceiptRetention + time.Hour) }
			service := NewService(t.Context(), Options{Store: store, Images: files, Parser: fakeParser{}, Location: time.UTC, Logger: quiet,
				Now: jumped, PruneAfter: after, KeepDeleted: ReceiptRetention})
			receipt := Receipt{ID: strings.Repeat("a", 32), Person: "主人", Status: StatusFailed, CreatedAt: time.Now(), UpdatedAt: time.Now()}
			if err := store.insertReceipt(t.Context(), receipt); err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.Exec(`INSERT INTO expenses (id, person, merchant, spent_at, currency, total_micros, created_at, updated_at, deleted_at)
				VALUES ('e1', '主人', '刚删的', 1, 'JPY', 1, 1, 1, ?)`, time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			service.Run(ctx)
			_, err = service.Receipt(t.Context(), "主人", receipt.ID)
			if pruned := errors.Is(err, ErrNotFound); pruned != (after == 0) {
				t.Errorf("清掉了没有：%v（%v）", pruned, err)
			}
			var kept int
			if err := store.db.QueryRow(`SELECT COUNT(*) FROM expenses`).Scan(&kept); err != nil || (kept == 0) != (after == 0) {
				t.Errorf("删掉的账目还剩 %d 笔（%v）", kept, err)
			}
		})
	}
}

// 整张只写了一个税率的，补给没写税率的各行；不影响记对的话（comments）不算要主人核对的。
func TestAgentParserSharedTaxRateAndComments(t *testing.T) {
	parser := AgentParser{Agent: brain.Agent{Model: scriptedModel{arguments: map[string]any{"readable": true, "merchant": "店", "currency": "JPY",
		"total": "300", "spent_at": "2026-12-23T12:00:00+09:00", "tax_rate": "8", "comments": []any{"找零 700 日元"},
		"items": []any{map[string]any{"name": "a", "amount": "100"}, map[string]any{"name": "b", "amount": "200", "tax_rate": "10"}}}}}}
	draft, err := parser.Parse(t.Context(), []Photo{{JPEG: []byte("jpeg")}}, nil, Hint{})
	if err != nil || draft.Items[0].TaxRate != "8" || draft.Items[1].TaxRate != "10" || len(draft.Remarks) != 0 {
		t.Errorf("%+v %v", draft, err)
	}
}
