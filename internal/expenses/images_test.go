package expenses

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// countingParser 记下每次交来几张图，草稿的店名写成「N 张」（测试直接看读的是哪一组图）。
// holdFirst 时第一次一直等到被取消（模拟还没读完就又改了图）。
type countingParser struct {
	mu        sync.Mutex
	calls     []int
	holdFirst bool
}

func (p *countingParser) Parse(ctx context.Context, photos []Photo, _ []Category, _ Hint) (Draft, error) {
	p.mu.Lock()
	p.calls = append(p.calls, len(photos))
	first := len(p.calls) == 1
	p.mu.Unlock()
	if first && p.holdFirst {
		<-ctx.Done()
		return Draft{}, ctx.Err()
	}
	spent := time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC)
	return Draft{Merchant: fmt.Sprintf("%d 张", len(photos)), SpentAt: &spent, Currency: "JPY", Total: "100"}, nil
}

func (p *countingParser) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func newImageService(t *testing.T, parser Parser) (*Service, *attachments.Files, *Store) {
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
	return NewService(context.Background(), Options{Store: store, Images: files, Parser: parser, Location: time.UTC, Logger: quiet}), files, store
}

func images(t *testing.T, n int) [][]byte {
	var list [][]byte
	for range n {
		list = append(list, pngBytes(t))
	}
	return list
}

// 一笔交几张图：一起读成一份草稿；入账后图跟着账目走（小票那边不再记），文件都在。
func TestReceiptWithSeveralImages(t *testing.T) {
	ctx := context.Background()
	parser := &countingParser{}
	service, files, store := newImageService(t, parser)
	receipt, _, err := service.Upload(ctx, "主人", images(t, 3), Hint{})
	if err != nil || len(receipt.Images) != 3 {
		t.Fatalf("交 3 张：%+v %v", receipt, err)
	}
	ready := waitParsed(t, service, "主人", receipt.ID)
	if ready.Status != StatusReady || ready.Draft.Merchant != "3 张" || !slices.Equal(ready.Images, receipt.Images) {
		t.Fatalf("3 张一起读成一份、顺序照交的：%+v", ready)
	}
	if _, err := service.ReceiptImage(ctx, "主人", receipt.ID, receipt.Images[2]); err != nil {
		t.Errorf("按编号取第 3 张：%v", err)
	}
	if _, err := service.ReceiptImage(ctx, "主人", receipt.ID, "别的"); !errors.Is(err, ErrNotFound) {
		t.Errorf("不是这一笔的图：%v", err)
	}
	expense, err := service.Confirm(ctx, "主人", receipt.ID, *ready.Draft, ConfirmOptions{})
	if err != nil || !slices.Equal(expense.Images, receipt.Images) {
		t.Fatalf("入账后图跟着账目：%+v %v", expense, err)
	}
	if stored, _ := service.Expense(ctx, "主人", expense.ID); !slices.Equal(stored.Images, receipt.Images) {
		t.Errorf("账目存着 3 张（按顺序）：%v", stored.Images)
	}
	if confirmed, _ := store.receipt(ctx, receipt.ID); len(confirmed.Images) != 0 {
		t.Errorf("入账了的小票不再记图：%v", confirmed.Images)
	}
	for _, id := range receipt.Images {
		if _, err := files.Read(id); err != nil {
			t.Errorf("文件都在：%v", err)
		}
	}
	for _, bad := range [][][]byte{nil, images(t, MaxImages+1)} {
		if _, _, err := service.Upload(ctx, "主人", bad, Hint{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%d 张：%v", len(bad), err)
		}
	}
}

// 没入账之前改图：加、删、调顺序都按新的几张重新读；还没读完就又改了，只存最后一次的结果。
func TestReceiptImageChangesReparse(t *testing.T) {
	ctx := context.Background()
	parser := &countingParser{holdFirst: true}
	service, files, _ := newImageService(t, parser)
	receipt, _, err := service.Upload(ctx, "主人", images(t, 1), Hint{})
	if err != nil {
		t.Fatal(err)
	}
	for parser.callCount() == 0 { // 第一次已经在读（一直等着）
		time.Sleep(time.Millisecond)
	}
	added, err := service.AddReceiptImage(ctx, "主人", receipt.ID, pngBytes(t))
	if err != nil || len(added.Images) != 2 || added.Status != StatusParsing || added.Revision != 1 {
		t.Fatalf("加一张：%+v %v", added, err)
	}
	ready := waitParsed(t, service, "主人", receipt.ID)
	if ready.Draft == nil || ready.Draft.Merchant != "2 张" {
		t.Fatalf("还没读完的那次取消，只存按 2 张读的：%+v", ready)
	}

	reordered, err := service.ReorderReceiptImages(ctx, "主人", receipt.ID, []string{added.Images[1], added.Images[0]})
	if err != nil || reordered.Images[0] != added.Images[1] {
		t.Fatalf("调顺序：%+v %v", reordered, err)
	}
	waitParsed(t, service, "主人", receipt.ID)
	if _, err := service.ReorderReceiptImages(ctx, "主人", receipt.ID, []string{added.Images[0], added.Images[0]}); !errors.Is(err, ErrInvalid) {
		t.Errorf("顺序里要是现有的图、每张一次：%v", err)
	}

	removed, err := service.RemoveReceiptImage(ctx, "主人", receipt.ID, added.Images[1])
	if err != nil || len(removed.Images) != 1 {
		t.Fatalf("去掉一张：%+v %v", removed, err)
	}
	if ready := waitParsed(t, service, "主人", receipt.ID); ready.Draft.Merchant != "1 张" {
		t.Errorf("按剩下的 1 张重新读：%+v", ready.Draft)
	}
	if _, err := files.Read(added.Images[1]); err == nil {
		t.Error("去掉的图，文件跟着删")
	}
	if _, err := service.RemoveReceiptImage(ctx, "主人", receipt.ID, removed.Images[0]); !errors.Is(err, ErrLastImage) {
		t.Errorf("最后一张不能去掉：%v", err)
	}
	for range MaxImages - 1 {
		if _, err := service.AddReceiptImage(ctx, "主人", receipt.ID, pngBytes(t)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := service.AddReceiptImage(ctx, "主人", receipt.ID, pngBytes(t)); !errors.Is(err, ErrImageLimit) {
		t.Errorf("到 %d 张就不能再加：%v", MaxImages, err)
	}
	if _, err := service.AddReceiptImage(ctx, "别人", receipt.ID, pngBytes(t)); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人的小票：%v", err)
	}
}

// 读好了的草稿交确认之前又改了图：这份草稿作废（确认报 ErrState），等新的读完。
func TestConfirmAfterImageChangeIsRejected(t *testing.T) {
	ctx := context.Background()
	parser := &countingParser{}
	service, _, _ := newImageService(t, parser)
	receipt := handIn(t, service, images(t, 1), Hint{})
	stale := waitParsed(t, service, "主人", receipt.ID)
	if _, err := service.AddReceiptImage(ctx, "主人", receipt.ID, pngBytes(t)); err != nil {
		t.Fatal(err)
	}
	ready := waitParsed(t, service, "主人", receipt.ID)
	if _, err := service.Confirm(ctx, "主人", receipt.ID, *stale.Draft, ConfirmOptions{Revision: &stale.Revision}); !errors.Is(err, ErrStaleDraft) {
		t.Errorf("按旧图读的草稿不能入账：%v", err)
	}
	settled := stale // 核对过以后、写进去之前又改了图
	settled.FiledBy = FiledByOwner
	if err := service.recordFiling(ctx, settled, Expense{ID: "x", Person: "主人", Merchant: "旧的", Total: money.Of(100, "JPY"),
		SpentAt: *ready.Draft.SpentAt}, false); !errors.Is(err, ErrState) {
		t.Errorf("入账的那一刻再核对：%v", err)
	}
	if _, err := service.Confirm(ctx, "主人", receipt.ID, *ready.Draft, ConfirmOptions{Revision: &ready.Revision}); err != nil {
		t.Errorf("新的那份能入账：%v", err)
	}
}

// 入账了的：加、删、调顺序都不重新读（模型不再被调用），金额不变；手记的也能补图。
func TestExpenseImagesDoNotReparse(t *testing.T) {
	ctx := context.Background()
	parser := &countingParser{}
	service, files, _ := newImageService(t, parser)
	at := time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC)
	expense, err := service.Create(ctx, "主人", Draft{Merchant: "ロピア", SpentAt: &at, Currency: "JPY", Total: "2300"})
	if err != nil || len(expense.Images) != 0 {
		t.Fatalf("手记的没有图：%+v %v", expense, err)
	}
	if _, err := service.ExpenseImage(ctx, "主人", expense.ID, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("没有图时取第一张：%v", err)
	}
	first, err := service.AddExpenseImage(ctx, "主人", expense.ID, pngBytes(t))
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.AddExpenseImage(ctx, "主人", expense.ID, pngBytes(t))
	if err != nil || len(second.Images) != 2 || second.Total != expense.Total {
		t.Fatalf("补两张，金额不变：%+v %v", second, err)
	}
	if parser.callCount() != 0 {
		t.Errorf("入账了的不重新读：调用了 %d 次", parser.callCount())
	}
	swapped, err := service.ReorderExpenseImages(ctx, "主人", expense.ID, []string{second.Images[1], second.Images[0]})
	if err != nil || swapped.Images[0] != second.Images[1] {
		t.Fatalf("调顺序：%+v %v", swapped, err)
	}
	if stored, _ := service.Expense(ctx, "主人", expense.ID); !slices.Equal(stored.Images, swapped.Images) {
		t.Errorf("存下的顺序：%v", stored.Images)
	}
	// 记录在、图片文件没了（还原了旧的库之后会有）：当成没有这张图
	if err := files.Remove(first.Images[0]); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{first.Images[0], swapped.Images[1]} {
		if _, err := service.ExpenseImage(ctx, "主人", expense.ID, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("图片文件没了：%v", err)
		}
	}
	if _, err := service.RemoveExpenseImage(ctx, "主人", expense.ID, first.Images[0]); err != nil {
		t.Fatal(err)
	}
	if left, _ := service.RemoveExpenseImage(ctx, "主人", expense.ID, second.Images[1]); len(left.Images) != 0 {
		t.Errorf("一张都不剩也行：%v", left.Images)
	}
	if _, err := files.Read(second.Images[1]); err != nil {
		t.Errorf("去掉的图，文件先留着（能撤销）：%v", err)
	}
}

// 升级：原来每笔一张图（receipts / expenses 的 attachment_id）迁成第 1 张；入账了的小票，图只记在账目那边。
func TestMigrateSingleImage(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "expenses.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := fstest.MapFS{}
	for _, name := range []string{"00001_expenses.sql", "00002_expense_vectors.sql"} {
		data, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		old["migrations/"+name] = &fstest.MapFile{Data: data}
	}
	if err := sqliteschema.Migrate(ctx, db, old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO receipts (id, person, attachment_id, status, created_at, updated_at) VALUES ('r1', '主人', 'img-open', 'ready', 1, 1);
		INSERT INTO receipts (id, person, attachment_id, status, expense_id, created_at, updated_at) VALUES ('r2', '主人', 'img-done', 'confirmed', 'e1', 1, 1);
		INSERT INTO expenses (id, person, merchant, spent_at, currency, total_micros, attachment_id, created_at, updated_at)
			VALUES ('e1', '主人', '店', 1, 'JPY', 100000000, 'img-done', 1, 1);
		INSERT INTO expenses (id, person, merchant, spent_at, currency, total_micros, created_at, updated_at)
			VALUES ('e2', '主人', '手记', 1, 'JPY', 100000000, 1, 1);`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	store, err := OpenStore(ctx, path)
	if err != nil {
		t.Fatalf("升级：%v", err)
	}
	defer store.Close()
	if open, _ := store.receipt(ctx, "r1"); !slices.Equal(open.Images, []string{"img-open"}) {
		t.Errorf("没入账的小票：%v", open.Images)
	}
	if done, _ := store.receipt(ctx, "r2"); len(done.Images) != 0 {
		t.Errorf("入账了的小票不再记图：%v", done.Images)
	}
	if expense, _ := store.expense(ctx, "e1"); !slices.Equal(expense.Images, []string{"img-done"}) {
		t.Errorf("账目：%v", expense.Images)
	}
	if manual, _ := store.expense(ctx, "e2"); len(manual.Images) != 0 {
		t.Errorf("手记的：%v", manual.Images)
	}
}
