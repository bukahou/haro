package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/expenses"
)

// 对话里交小票：图按写给模型的编号认、照给的顺序交，重复写的只算一次，主人说过的分类和话一起交；出一张卡片。
// 编造的编号、不认识的分类、太多张、已经没有了的图退回去；没认出本人的不做；没有对话里的图可取时没有这个工具。
func TestFileReceipt(t *testing.T) {
	store, err := expenses.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	files, err := attachments.OpenFiles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := expenses.NewService(t.Context(), expenses.Options{Store: store, Images: files, Parser: noReceipts{}, Location: time.UTC, Logger: quietLogger})
	t.Cleanup(service.Wait)
	asked := [][]string{}
	pictures := func(_ context.Context, person string, ids []string) (found []attachments.Picture, err error) {
		asked = append(asked, append([]string{person}, ids...))
		if slices.Contains(ids, "gone") {
			return nil, ErrPictureGone
		}
		for _, id := range ids {
			found = append(found, attachments.Picture{JPEG: []byte("图" + id), TakenAt: "2026-12-20T12:00:00"})
		}
		return found, nil
	}
	cash := ExpenseMoney{CurrencyOf: func(context.Context, string) string { return "JPY" }, Rates: fixedRates{}}
	box, err := NewToolbox(t.Context(), quietLogger, ExpenseTools(service, pictures, cash, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)

	var cards []brain.Card
	file := func(ctx context.Context, arguments map[string]any) (fileReceiptOutput, error) {
		cards = nil
		ctx = brain.CollectCards(ctx, func(card brain.Card) { cards = append(cards, card) })
		ctx = brain.WithTranscript(ctx, []brain.ChatMessage{{Role: brain.RoleUser, Images: [][]byte{{1}, {2}, {3}},
			Attachments: []brain.Attachment{{ID: "aaaaaaaa11"}, {ID: "bbbbbbbb22"}, {ID: "gone"}}}})
		return callJSONWith[fileReceiptOutput](t, ctx, box, FileReceiptTool, arguments)
	}
	out, err := file(ownerTurn(), map[string]any{"images": []any{"bbbbbbbb", "aaaaaaaa", "bbbbbbbb"}, "category": "dining", "note": "和小李"})
	if err != nil || out.Status != expenses.StatusParsing || out.HandedInBefore || len(cards) != 1 || cards[0].Kind != brain.CardReceipt || cards[0].ReceiptID != out.ReceiptID ||
		!slices.Equal(asked[0], []string{"主人", "bbbbbbbb22", "aaaaaaaa11"}) {
		t.Fatalf("%+v %v，卡片 %+v，取的图 %v", out, err, cards, asked)
	}
	receipt, err := service.Receipt(t.Context(), "主人", out.ReceiptID)
	if err != nil || len(receipt.Images) != 2 || receipt.CategoryHint != "dining" || receipt.NoteHint != "和小李" || len(receipt.PhotoTimes) != 2 {
		t.Errorf("交上去的：%+v %v", receipt, err)
	}
	if first, _ := files.Read(receipt.Images[0]); string(first) != "图bbbbbbbb22" {
		t.Errorf("顺序照给的：第一张是 %q", first)
	}
	service.Wait()
	if again, err := file(ownerTurn(), map[string]any{"images": []any{"aaaaaaaa", "bbbbbbbb"}}); err != nil || !again.HandedInBefore || again.ReceiptID != out.ReceiptID || len(cards) != 1 {
		t.Errorf("交过的再交：%+v %v", again, err)
	}
	for name, arguments := range map[string]map[string]any{
		"编造的编号": {"images": []any{"cccccccc"}}, "整个附件编号不算": {"images": []any{"aaaaaaaa11"}}, "没写图": {"images": []any{}},
		"图没有了": {"images": []any{"gone"}}, "不认识的分类": {"images": []any{"aaaaaaaa"}, "category": "吃饭"},
		"太多张": {"images": []any{"1", "2", "3", "4", "5", "6"}},
	} {
		if out, err := file(ownerTurn(), arguments); !errors.Is(err, brain.ErrInvalidArguments) || len(cards) != 0 {
			t.Errorf("%s：%+v %v，卡片 %v", name, out, err, cards)
		}
	}
	if _, err := file(brain.WithSpeaker(t.Context(), "主人"), map[string]any{"images": []any{"aaaaaaaa"}}); !errors.Is(err, brain.ErrOwnerOnly) {
		t.Errorf("没认出本人：%v", err)
	}

	described := func(box *Toolbox, name string) string {
		for _, spec := range box.Specs() {
			if spec.Name == name {
				return spec.Description
			}
		}
		return ""
	}
	bare, _ := newExpenseBox(t)
	if described(bare, FileReceiptTool) != "" || strings.Contains(described(bare, AddExpenseTool), FileReceiptTool) {
		t.Error("取不到对话里的图时没有这个工具，别的工具也不提它")
	}
	if !strings.Contains(described(box, AddExpenseTool), FileReceiptTool) {
		t.Error("记一笔的说明里要写明小票用哪个")
	}
}
