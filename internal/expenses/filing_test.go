package expenses

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/money"
)

// drafting 是读什么都交回 draft 的解析。
type drafting struct{ draft Draft }

func (p drafting) Parse(_ context.Context, _ []Photo, _ []Category, hint Hint) (Draft, error) {
	draft := p.draft
	draft.Note = hint.Note
	if hint.Category != "" {
		draft.Category = hint.Category
	}
	return draft, nil
}

// clearDraft 是一张读得准的小票：12-20 12:30，拉面店，1200 日元。
func clearDraft() Draft {
	yes, spent := true, time.Date(2026, 12, 20, 12, 30, 0, 0, time.UTC)
	return Draft{Merchant: "麺屋", SpentAt: &spent, Currency: "JPY", Total: "1200", Tax: "88", ItemsIncludeTax: &yes, Category: "dining", PaymentMethod: "現金",
		Items: []DraftItem{{Name: "ラーメン", Amount: "1000"}, {Name: "味玉", Amount: "200"}}}
}

// matching 按给的办法认小票；calls 是问了几次。
type matching struct {
	calls atomic.Int32
	say   func(call int, recorded []Expense) Matching
	bill  func(billings []Billing) Matching // 有固定支出要认时怎么说；nil = 照 say
}

func (m *matching) Match(_ context.Context, _ Draft, recorded []Expense, billings []Billing) (Matching, error) {
	call := int(m.calls.Add(1))
	if len(billings) > 0 && m.bill != nil {
		return m.bill(billings), nil
	}
	return m.say(call, recorded), nil
}

func first(_ int, recorded []Expense) Matching { return Matching{Same: recorded[0].ID} }
func none(_ int, recorded []Expense) Matching  { return Matching{RuledOut: expenseIDsOf(recorded)} }
func unsure(int, []Expense) Matching           { return Matching{} }

func filingLedger(t *testing.T, draft Draft, say func(int, []Expense) Matching) (*ledger, *matching) {
	t.Helper()
	matcher := &matching{say: say}
	l := newLedger(t, func(options *Options) { options.Parser, options.Matcher = drafting{draft}, matcher })
	l.now = time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	return l, matcher
}

// said 主人口头记了一笔 1200 的午饭。
func (l *ledger) said(t *testing.T, at time.Time) Expense {
	t.Helper()
	return must[Expense](t)(l.Create(t.Context(), "主人", Draft{Merchant: "午饭", SpentAt: &at, Currency: "JPY", Total: "1200", Category: "entertainment", Note: "和小李"}))
}

func (l *ledger) receiptNow(t *testing.T, id string) Receipt {
	t.Helper()
	return must[Receipt](t)(l.Receipt(t.Context(), "主人", id))
}

// 读得准的直接入账，记成一次改动；撤销以后小票回到「读好了」、图还给它，等主人的天数重新算，再读得准也不直接入账；能找回。
func TestAccurateReceiptIsFiled(t *testing.T) {
	l, _ := filingLedger(t, clearDraft(), none)
	receipt := handIn(t, l.Service, images(t, 2), Hint{Note: "加班"})
	filed := waitParsed(t, l.Service, "主人", receipt.ID)
	change := l.latest(t)
	if filed.Status != StatusConfirmed || filed.FiledBy != FiledAuto || filed.Merged || filed.ChangeID != change.ID || len(filed.Images) != 0 {
		t.Fatalf("应直接入账：%+v", filed)
	}
	expense := must[Expense](t)(l.Expense(t.Context(), "主人", filed.ExpenseID))
	if expense.Merchant != "麺屋" || expense.Note != "加班" || !expense.FromOutside || !slices.Equal(expense.Images, receipt.Images) || expense.ReceiptID != receipt.ID {
		t.Errorf("入的账：%+v", expense)
	}
	filing := must[Filing](t)(FilingInChange(change))
	if change.Action != changes.ActionCreated || filing.FiledBy != FiledAuto || filing.ReceiptID != receipt.ID || filing.Merged {
		t.Errorf("改动：%+v %+v", change, filing)
	}
	after := l.look(t)

	l.now = l.now.Add(29 * 24 * time.Hour)
	must[changes.Change](t)(l.UndoChange(t.Context(), "主人", change.ID))
	back := l.receiptNow(t, receipt.ID)
	if back.Status != StatusReady || !back.Returned || back.ExpenseID != "" || back.FiledBy != "" || !slices.Equal(back.Images, receipt.Images) ||
		back.Draft == nil || back.Draft.Merchant != "麺屋" || l.look(t) != "" {
		t.Fatalf("撤销以后：%+v，账目 %q", back, l.look(t))
	}
	l.now = l.now.Add(2 * 24 * time.Hour) // 交上来已经 31 天，退回来才 2 天
	l.prune(t)
	if _, err := l.ReceiptImage(t.Context(), "主人", receipt.ID, receipt.Images[1]); err != nil {
		t.Errorf("退回来的小票，图要还在：%v", err)
	}
	must[changes.Change](t)(l.RedoChange(t.Context(), "主人", change.ID))
	if again := l.receiptNow(t, receipt.ID); l.look(t) != after || again.Status != StatusConfirmed || again.FiledBy != FiledAuto || again.ChangeID != change.ID || len(again.Images) != 0 {
		t.Errorf("找回以后：%+v", again)
	}

	must[changes.Change](t)(l.UndoChange(t.Context(), "主人", change.ID))
	l.parser = fakeParser{unreadable: true} // 图没换，重新读却没读成
	must[Receipt](t)(l.ReorderReceiptImages(t.Context(), "主人", receipt.ID, receipt.Images))
	if waitParsed(t, l.Service, "主人", receipt.ID).Status != StatusFailed || must[changes.Change](t)(l.Change(t.Context(), "主人", change.ID)).Status.CanRedo {
		t.Error("小票现在不是「解析好了」，那次入账找不回来")
	}
	l.parser = drafting{clearDraft()}
	reordered := must[Receipt](t)(l.ReorderReceiptImages(t.Context(), "主人", receipt.ID, []string{receipt.Images[1], receipt.Images[0]}))
	if reread := waitParsed(t, l.Service, "主人", reordered.ID); reread.Status != StatusReady {
		t.Errorf("主人撤销过的，重新读了也不直接入账：%+v", reread)
	}
	if must[changes.Change](t)(l.Change(t.Context(), "主人", change.ID)).Status.CanRedo {
		t.Error("小票又动过，那次入账找不回来了")
	}
	if _, err := l.RedoChange(t.Context(), "主人", change.ID); !errors.Is(err, changes.ErrChanged) {
		t.Errorf("硬要找回：%v", err)
	}
	// 撤销时删掉的那笔账到期彻底删，不能带走已经退回来的小票
	l.now = l.now.Add(31 * 24 * time.Hour)
	if err := l.pruneDeleted(t.Context()); err != nil {
		t.Fatal(err)
	}
	if held := l.receiptNow(t, receipt.ID); held.Status != StatusReady || len(held.Images) != 2 {
		t.Errorf("账目彻底删了以后的小票：%+v", held)
	}
	if err := l.Discard(t.Context(), "主人", receipt.ID); err != nil {
		t.Errorf("退回来的能作废：%v", err)
	}
}

// 只有对得上、必填的齐全、没有拿不准的、没有倒推的才直接入账；别的留给主人。
func TestWhatIsLeftToTheOwner(t *testing.T) {
	for name, change := range map[string]func(*Draft){
		"对不上":      func(d *Draft) { d.Total = "1300" },
		"没有合计":     func(d *Draft) { d.Total = "" },
		"没有明细":     func(d *Draft) { d.Items = nil },
		"没有店名":     func(d *Draft) { d.Merchant = " " },
		"没有时间":     func(d *Draft) { d.SpentAt = nil },
		"时间在以后":    func(d *Draft) { d.SpentAt = new(d.SpentAt.AddDate(0, 0, 3)) },
		"时间早得不像":   func(d *Draft) { d.SpentAt = new(d.SpentAt.AddDate(-18, 0, 0)) },
		"时间拿不准":    func(d *Draft) { d.Uncertain = []string{"spent_at"} },
		"一行拿不准":    func(d *Draft) { d.Items[1].Uncertain = []string{"name"} },
		"要主人留意":    func(d *Draft) { d.Remarks = []string{"一张图里有两笔"} },
		"有一行是倒推的":  func(d *Draft) { d.Items[1].Amount = "" },
		"币种不对":     func(d *Draft) { d.Currency = "日元" },
		"数量写的不是数字": func(d *Draft) { d.Items[0].Quantity = "一" },
	} {
		draft := clearDraft()
		change(&draft)
		l, _ := filingLedger(t, draft, none)
		receipt := waitParsed(t, l.Service, "主人", handIn(t, l.Service, images(t, 1), Hint{}).ID)
		if receipt.Status != StatusReady || l.look(t) != "" {
			t.Errorf("%s：应留给主人，成了 %s", name, receipt.Status)
		}
		if name == "有一行是倒推的" && (receipt.Draft.Items[1].Amount != "200" || !receipt.Draft.Items[1].AmountDerived) {
			t.Errorf("倒推：%+v", receipt.Draft.Items[1])
		}
	}
	l, _ := filingLedger(t, clearDraft(), none) // 建议加的分类、没有分类：不影响准不准
	if receipt := waitParsed(t, l.Service, "主人", handIn(t, l.Service, images(t, 1), Hint{}).ID); receipt.Status != StatusConfirmed {
		t.Errorf("阳性对照：%s", receipt.Status)
	}
}

// 合并：明细以小票的为准，主人说过的分类和说明留着，图接在后面，一次改动；拆开以后两边都是原来的样子，还能再合上。
func TestReceiptIsMergedIntoWhatWasSaid(t *testing.T) {
	l, matcher := filingLedger(t, clearDraft(), first)
	said := l.said(t, clearDraft().SpentAt.Add(20*time.Hour)) // 第二天早上才说起
	said = must[Expense](t)(l.AddExpenseImage(t.Context(), "主人", said.ID, pngBytes(t)))
	before := l.look(t)
	receipt := handIn(t, l.Service, images(t, 2), Hint{Note: "报销"})
	filed := waitParsed(t, l.Service, "主人", receipt.ID)
	if filed.Status != StatusConfirmed || !filed.Merged || filed.FiledBy != FiledAuto || filed.ExpenseID != said.ID || matcher.calls.Load() != 1 {
		t.Fatalf("应合并：%+v", filed)
	}
	merged := must[Expense](t)(l.Expense(t.Context(), "主人", said.ID))
	if merged.Merchant != "麺屋" || len(merged.Items) != 2 || !merged.SpentAt.Equal(*clearDraft().SpentAt) || merged.Category != "entertainment" ||
		merged.Note != "和小李\n报销" || merged.PaymentMethod != "現金" || !merged.CreatedAt.Equal(said.CreatedAt) ||
		!slices.Equal(merged.Images, slices.Concat(said.Images, receipt.Images)) {
		t.Errorf("合并成了 %+v", merged)
	}
	after, change := l.look(t), l.latest(t)
	if filing := must[Filing](t)(FilingInChange(change)); change.Action != changes.ActionUpdated || change.ID != filed.ChangeID || !filing.Merged || filing.FiledBy != FiledAuto {
		t.Errorf("改动：%+v %+v", change, filing)
	}
	for range 2 {
		must[changes.Change](t)(l.UndoChange(t.Context(), "主人", change.ID))
		back := l.receiptNow(t, receipt.ID)
		if l.look(t) != before || back.Status != StatusReady || !slices.Equal(back.Images, receipt.Images) || back.Merged {
			t.Fatalf("拆开以后账目\n%s\n应为\n%s\n小票 %+v", l.look(t), before, back)
		}
		var removed int
		if err := l.store.db.QueryRow(`SELECT COUNT(*) FROM removed_images`).Scan(&removed); err != nil || removed != 0 {
			t.Errorf("还给小票的图不能再记成从账目里去掉的：%d 张 %v", removed, err)
		}
		must[changes.Change](t)(l.RedoChange(t.Context(), "主人", change.ID))
		if again := l.receiptNow(t, receipt.ID); l.look(t) != after || again.Status != StatusConfirmed || !again.Merged || len(again.Images) != 0 {
			t.Fatalf("再合上：%+v\n%s", again, l.look(t))
		}
	}
	l.remove(t, said.ID) // 合并过的账删了、到期：小票跟着没了，图的文件都删掉
	l.now = l.now.Add(31 * 24 * time.Hour)
	l.prune(t)
	if _, err := l.Receipt(t.Context(), "主人", receipt.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("账目彻底删了，小票：%v", err)
	}
	for _, image := range merged.Images {
		if _, err := l.images.Read(image); err == nil {
			t.Error("图的文件还在")
		}
	}
}

// 找的只是同一个人、同币种、金额一样、日子差一天以内的；模型拿不准、像的已经有小票、太多笔的都留给主人，说都不是的才另记一笔。
func TestLookalikesAreNotMergedOnAGuess(t *testing.T) {
	noon := *clearDraft().SpentAt
	settle := func(t *testing.T, say func(int, []Expense) Matching, before func(l *ledger)) (*ledger, *matching, Receipt) {
		l, matcher := filingLedger(t, clearDraft(), say)
		before(l)
		return l, matcher, waitParsed(t, l.Service, "主人", handIn(t, l.Service, images(t, 1), Hint{}).ID)
	}
	t.Run("拿不准", func(t *testing.T) {
		l, _, receipt := settle(t, unsure, func(l *ledger) { l.said(t, noon) })
		matches := must[[]Match](t)(l.Matches(t.Context(), receipt))
		if receipt.Status != StatusReady || len(matches) != 1 || matches[0].Likely || matches[0].Filed() {
			t.Errorf("%s，%+v", receipt.Status, matches)
		}
	})
	t.Run("都不是", func(t *testing.T) {
		_, matcher, receipt := settle(t, none, func(l *ledger) { l.said(t, noon) })
		if receipt.Status != StatusConfirmed || receipt.Merged || matcher.calls.Load() != 1 {
			t.Errorf("应另记一笔：%+v", receipt)
		}
	})
	t.Run("不像的不问模型", func(t *testing.T) {
		_, matcher, receipt := settle(t, first, func(l *ledger) {
			l.said(t, noon.AddDate(0, 0, 2))  // 隔了两天
			l.said(t, noon.AddDate(0, 0, -2)) //
			must[Expense](t)(l.Create(t.Context(), "主人", Draft{Merchant: "午饭", SpentAt: &noon, Currency: "JPY", Total: "1201"}))
			must[Expense](t)(l.Create(t.Context(), "主人", Draft{Merchant: "午饭", SpentAt: &noon, Currency: "USD", Total: "1200"}))
			must[Expense](t)(l.Create(t.Context(), "别人", Draft{Merchant: "午饭", SpentAt: &noon, Currency: "JPY", Total: "1200"}))
		})
		if receipt.Merged || receipt.Status != StatusConfirmed || matcher.calls.Load() != 0 {
			t.Errorf("问了 %d 次：%+v", matcher.calls.Load(), receipt)
		}
	})
	t.Run("太多笔", func(t *testing.T) {
		l, matcher, receipt := settle(t, first, func(l *ledger) {
			for i := range maxMatches + 1 {
				l.said(t, noon.Add(time.Duration(i)*time.Minute))
			}
		})
		if matches := must[[]Match](t)(l.Matches(t.Context(), receipt)); receipt.Status != StatusReady || matcher.calls.Load() != 0 || len(matches) != maxMatches {
			t.Errorf("%s，问了 %d 次，列了 %d 笔", receipt.Status, matcher.calls.Load(), len(matches))
		}
	})
	t.Run("像的那笔图满了", func(t *testing.T) {
		_, _, receipt := settle(t, first, func(l *ledger) {
			said := l.said(t, noon)
			for range MaxImages {
				must[Expense](t)(l.AddExpenseImage(t.Context(), "主人", said.ID, pngBytes(t)))
			}
		})
		if receipt.Status != StatusReady {
			t.Errorf("合不进去的留给主人：%s", receipt.Status)
		}
	})
	t.Run("同一张小票换个角度又拍了一次", func(t *testing.T) {
		l, _, receipt := settle(t, first, func(l *ledger) {
			waitParsed(t, l.Service, "主人", handIn(t, l.Service, images(t, 1), Hint{}).ID)
		})
		matches := must[[]Match](t)(l.Matches(t.Context(), receipt))
		if receipt.Status != StatusReady || len(matches) != 1 || !matches[0].Likely || !matches[0].Filed() || strings.Count(l.look(t), "麺屋") != 1 {
			t.Errorf("不能悄悄记两笔：%s %+v\n%s", receipt.Status, matches, l.look(t))
		}
		if _, err := l.Confirm(t.Context(), "主人", receipt.ID, *receipt.Draft, ConfirmOptions{MergeInto: matches[0].Expense.ID}); !errors.Is(err, ErrHasReceipt) {
			t.Errorf("合进已经有小票的：%v", err)
		}
	})
}

// 主人自己选合进哪一笔：金额不用一样；别人的、没有的不行。
func TestOwnerMerges(t *testing.T) {
	draft := clearDraft()
	draft.Uncertain = []string{"merchant"}
	l, _ := filingLedger(t, draft, none)
	said := must[Expense](t)(l.Create(t.Context(), "主人", Draft{Merchant: "午饭", SpentAt: draft.SpentAt, Currency: "JPY", Total: "1180"}))
	before := l.look(t)
	receipt := waitParsed(t, l.Service, "主人", handIn(t, l.Service, images(t, 1), Hint{Category: "travel"}).ID)
	if _, err := l.Confirm(t.Context(), "主人", receipt.ID, *receipt.Draft, ConfirmOptions{MergeInto: "没有"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("没有的：%v", err)
	}
	merged := must[Expense](t)(l.Confirm(t.Context(), "主人", receipt.ID, *receipt.Draft, ConfirmOptions{Revision: &receipt.Revision, MergeInto: said.ID}))
	if merged.ID != said.ID || merged.Total.Decimal() != "1200" || merged.Category != "travel" || merged.FromOutside {
		t.Errorf("合成了 %+v", merged)
	}
	must[changes.Change](t)(l.UndoChange(t.Context(), "主人", l.receiptNow(t, receipt.ID).ChangeID))
	if l.look(t) != before {
		t.Errorf("拆开以后：%s", l.look(t))
	}
}

// 读完到入账之间主人动了什么，都不能按旧的入账。
func TestNothingIsFiledBehindTheOwnersBack(t *testing.T) {
	during := func(t *testing.T, act func(l *ledger, receipt Receipt), say func(int, []Expense) Matching) (*ledger, *matching, Receipt) {
		var l *ledger
		var receipt Receipt
		handed := make(chan struct{})
		l, matcher := filingLedger(t, clearDraft(), func(call int, recorded []Expense) Matching {
			if <-handed; call == 1 {
				act(l, receipt)
			}
			return say(call, recorded)
		})
		l.said(t, *clearDraft().SpentAt)
		receipt = handIn(t, l.Service, images(t, 1), Hint{})
		close(handed)
		return l, matcher, receipt
	}
	t.Run("加了一张图", func(t *testing.T) {
		l, matcher, receipt := during(t, func(l *ledger, receipt Receipt) {
			must[Receipt](t)(l.AddReceiptImage(t.Context(), "主人", receipt.ID, pngBytes(t)))
		}, first)
		l.Wait()
		filed := l.receiptNow(t, receipt.ID)
		if expense := must[Expense](t)(l.Expense(t.Context(), "主人", filed.ExpenseID)); filed.Revision != 1 || len(expense.Images) != 2 || matcher.calls.Load() != 2 {
			t.Errorf("要按新的两张读完再合：%+v", expense)
		}
	})
	t.Run("删了账号", func(t *testing.T) {
		l, _, receipt := during(t, func(l *ledger, _ Receipt) {
			if err := l.ErasePerson(t.Context(), "主人"); err != nil {
				t.Error(err)
			}
		}, none)
		l.Wait()
		if _, err := l.Receipt(t.Context(), "主人", receipt.ID); !errors.Is(err, ErrNotFound) || l.look(t) != "" {
			t.Errorf("删掉的又回来了：%v %s", err, l.look(t))
		}
	})
	t.Run("像的那笔改了金额", func(t *testing.T) {
		l, matcher, receipt := during(t, func(l *ledger, _ Receipt) {
			said := must[[]Expense](t)(l.Expenses(t.Context(), "主人", Filter{From: l.now.AddDate(-1, 0, 0), To: l.now.AddDate(1, 0, 0)}))[0]
			must[Expense](t)(l.Amend(t.Context(), "主人", said.ID, func(draft *Draft) { draft.Total = "1500" }))
		}, first)
		l.Wait()
		if filed := l.receiptNow(t, receipt.ID); filed.Merged || filed.Status != StatusConfirmed || matcher.calls.Load() != 1 {
			t.Errorf("那笔已经不像了，应另记：%+v", filed)
		}
	})
	t.Run("这时候又说了一笔", func(t *testing.T) {
		l, matcher, receipt := during(t, func(l *ledger, _ Receipt) { l.said(t, clearDraft().SpentAt.Add(time.Minute)) }, func(call int, recorded []Expense) Matching {
			if call == 1 {
				return none(call, recorded)
			}
			return unsure(call, recorded)
		})
		l.Wait()
		if filed := l.receiptNow(t, receipt.ID); filed.Status != StatusReady || matcher.calls.Load() != 2 {
			t.Errorf("要把新的那笔也给模型看：%s，问了 %d 次", filed.Status, matcher.calls.Load())
		}
	})
}

// 同样的图再交一次给原来那张，不另记；同时交几次也只有一张。没读成的重新读，入的账删掉了的才算新交的。
func TestSamePhotosAreHandedInOnce(t *testing.T) {
	l, _ := filingLedger(t, clearDraft(), none)
	photos := images(t, 2)
	type outcome struct {
		receipt Receipt
		again   bool
	}
	const hands = 8
	l.files.slow = 5 * time.Millisecond // 存图的时候，后来的正好在看交没交过
	results := make(chan outcome, hands)
	for range hands {
		go func() {
			receipt, again, err := l.Upload(t.Context(), "主人", photos, Hint{})
			if err != nil {
				t.Error(err)
			}
			results <- outcome{receipt, again}
		}()
	}
	one, taken := <-results, 0
	for i, result := 1, one; ; i, result = i+1, <-results {
		if !result.again {
			taken++
		}
		if result.receipt.ID != one.receipt.ID {
			t.Errorf("同时交几次，应是同一张：%s %s", result.receipt.ID, one.receipt.ID)
		}
		if i == hands {
			break
		}
	}
	if taken != 1 {
		t.Fatalf("应只收下一次，收了 %d 次", taken)
	}
	filed := waitParsed(t, l.Service, "主人", one.receipt.ID)
	swapped, again, err := l.Upload(t.Context(), "主人", [][]byte{photos[1], photos[0]}, Hint{})
	if err != nil || !again || swapped.ID != filed.ID || swapped.Status != StatusConfirmed {
		t.Errorf("换个顺序再交：%+v %v %v", swapped, again, err)
	}
	if other, again, _ := l.Upload(t.Context(), "主人", photos[:1], Hint{}); again || other.ID == filed.ID {
		t.Error("只交其中一张是另一笔")
	}
	if other, again, _ := l.Upload(t.Context(), "别人", photos, Hint{}); again || other.ID == filed.ID {
		t.Error("别人的不算")
	}
	l.Wait()
	l.remove(t, filed.ExpenseID)
	if fresh, again, _ := l.Upload(t.Context(), "主人", photos, Hint{}); again || fresh.ID == filed.ID {
		t.Error("那笔账删了，再交是新的一笔")
	}
	l.Wait()

	failing, _ := newService(t, fakeParser{unreadable: true})
	failed := waitParsed(t, failing, "主人", handIn(t, failing, photos, Hint{}).ID)
	failing.parser = drafting{clearDraft()}
	retried, again, err := failing.Upload(t.Context(), "主人", photos, Hint{Note: "补的"})
	if err != nil || !again || retried.ID != failed.ID || retried.Status != StatusParsing {
		t.Fatalf("没读成的再交：%+v %v %v", retried, again, err)
	}
	if read := waitParsed(t, failing, "主人", failed.ID); read.Status != StatusConfirmed || read.NoteHint != "补的" {
		t.Errorf("应重新读：%+v", read)
	}
}

// 读好了存不进去：再试几次；一直不成就标成没读成，主人能作废，不会一直停在「在读」。
func TestReadingThatCannotBeStored(t *testing.T) {
	l, _ := filingLedger(t, clearDraft(), none)
	l.storeRetries = []time.Duration{0, time.Millisecond, 300 * time.Millisecond}
	block := func() {
		if _, err := l.store.db.Exec(`CREATE TRIGGER refuse BEFORE UPDATE OF status ON receipts WHEN NEW.status = 'ready' BEGIN SELECT RAISE(ABORT, '写不进'); END`); err != nil {
			t.Fatal(err)
		}
	}
	block()
	receipt := handIn(t, l.Service, images(t, 1), Hint{})
	failed := waitParsed(t, l.Service, "主人", receipt.ID)
	if failed.Status != StatusFailed || failed.Failure != FailureUnavailable || l.look(t) != "" {
		t.Fatalf("应标成没读成：%+v", failed)
	}
	if err := l.Discard(t.Context(), "主人", receipt.ID); err != nil {
		t.Errorf("要能作废：%v", err)
	}
	second := handIn(t, l.Service, images(t, 1), Hint{})
	time.Sleep(100 * time.Millisecond) // 前两次没存进去
	if _, err := l.store.db.Exec(`DROP TRIGGER refuse`); err != nil {
		t.Fatal(err)
	}
	if stored := waitParsed(t, l.Service, "主人", second.ID); stored.Status != StatusConfirmed {
		t.Errorf("库好了以后应存进去：%s", stored.Status)
	}
}

// 旧版的程序会把入了账 30 天的小票记录清掉：再升上来撤销入账，照账目重新建一张，图不丢。
func TestReturnWhenTheReceiptRecordIsGone(t *testing.T) {
	l, _ := filingLedger(t, clearDraft(), first)
	said := l.said(t, *clearDraft().SpentAt)
	receipt := handIn(t, l.Service, images(t, 1), Hint{})
	filed := waitParsed(t, l.Service, "主人", receipt.ID)
	if _, err := l.store.db.Exec(`DELETE FROM receipts`); err != nil {
		t.Fatal(err)
	}
	must[changes.Change](t)(l.UndoChange(t.Context(), "主人", filed.ChangeID))
	back := l.receiptNow(t, receipt.ID)
	if back.Status != StatusReady || back.Draft.Merchant != "麺屋" || !slices.Equal(back.Images, receipt.Images) {
		t.Errorf("重新建的小票：%+v", back)
	}
	if expense := must[Expense](t)(l.Expense(t.Context(), "主人", said.ID)); expense.Merchant != "午饭" || len(expense.Images) != 0 {
		t.Errorf("拆开以后的账：%+v", expense)
	}
}

// 旧版撤销入账只删账目，小票还标着已入账（满 30 天就清掉记录）：升上来以后照样能找回，图留在账上。
func TestRedoWhatTheOldVersionUndid(t *testing.T) {
	for name, pruned := range map[string]bool{"小票还标着已入账": false, "小票的记录清掉了": true} {
		l, _ := filingLedger(t, clearDraft(), none)
		receipt := handIn(t, l.Service, images(t, 2), Hint{})
		filed := waitParsed(t, l.Service, "主人", receipt.ID)
		must[changes.Change](t)(l.log.Undo(t.Context(), viewer("主人"), filed.ChangeID))
		if pruned {
			if _, err := l.store.db.Exec(`DELETE FROM receipts`); err != nil {
				t.Fatal(err)
			}
		}
		must[changes.Change](t)(l.RedoChange(t.Context(), "主人", filed.ChangeID))
		if back := must[Expense](t)(l.Expense(t.Context(), "主人", filed.ExpenseID)); !slices.Equal(back.Images, receipt.Images) {
			t.Errorf("%s：找回的账 %+v", name, back)
		}
		l.now = l.now.Add(31 * 24 * time.Hour)
		l.prune(t)
		for _, id := range receipt.Images {
			if _, err := l.images.Read(id); err != nil {
				t.Errorf("%s：找回来的，图不该到期清掉：%v", name, err)
			}
		}
	}
}

// answering 是照给的办法调用工具的模型。
type answering func(request brain.ChatRequest) []brain.ToolCall

func (m answering) StreamReply(_ context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	return func(yield func(brain.ReplyDelta, error) bool) {
		yield(brain.ReplyDelta{Stop: brain.StopCompleted, ToolCalls: m(request)}, nil)
	}
}

// 「认小票」的代理：候选编上号给它，按编号交回；写错的编号、没答的不当成认出来了。
func TestAgentMatcher(t *testing.T) {
	spent := time.Date(2026, 12, 20, 3, 30, 0, 0, time.UTC)
	recorded := []Expense{{ID: "a", Merchant: "午饭", SpentAt: spent, ReceiptID: ""}, {ID: "b", Merchant: "麺屋", SpentAt: spent, ReceiptID: "r"}}
	paid := Expense{Total: money.Of(8123, "JPY")}
	billings := []Billing{{Fixed: FixedCost{ID: "f", Name: "电费", Note: "合同在她名下"}, Slots: []BillSlot{{Day: date(2026, 12, 27)}}},
		{Fixed: FixedCost{ID: "g", Name: "水费"}, Slots: []BillSlot{{Day: date(2026, 12, 20), Recorded: &paid}}}}
	ask := func(calls ...brain.ToolCall) (Matching, brain.ChatRequest, error) {
		var asked brain.ChatRequest
		model := answering(func(request brain.ChatRequest) []brain.ToolCall { asked = request; return calls })
		result, err := AgentMatcher{Agent: brain.Agent{Model: model, Instructions: "说明"}, Location: time.FixedZone("JST", 9*3600)}.Match(t.Context(), clearDraft(), recorded, billings)
		return result, asked, err
	}
	verdict := func(arguments map[string]any) brain.ToolCall {
		return brain.ToolCall{ID: "1", Name: matchTool, Arguments: arguments}
	}
	same, request, err := ask(verdict(map[string]any{"verdict": "same", "number": 2}))
	if text := request.Messages[1].Text; err != nil || same.Same != "b" || !strings.Contains(text, `1. "午饭"，2026-12-20 12:30`) ||
		!strings.Contains(text, "口头说的") || !strings.Contains(text, "照另一张小票记的") || !strings.Contains(text, "味玉") {
		t.Errorf("%+v %v\n%s", same, err, text)
	}
	if different, _, _ := ask(verdict(map[string]any{"verdict": "different"})); !slices.Equal(different.RuledOut, []string{"a", "b", "fixed:f", "fixed:g"}) || different.Same != "" {
		t.Errorf("都不是：%+v", different)
	}
	for _, unclear := range []map[string]any{{"verdict": "unsure", "number": 1}, {"verdict": "same", "number": 5}, {"verdict": "same"}, {"verdict": "也许"}} {
		if got, _, err := ask(verdict(unclear)); err != nil || got.Same != "" || got.RuledOut != nil {
			t.Errorf("%v：%+v %v", unclear, got, err)
		}
	}
	bill, request, _ := ask(verdict(map[string]any{"verdict": "same", "number": 3, "not": []any{4, 1, 3, 9}}))
	if text := request.Messages[1].Text; bill.Same != "fixed:f" || !slices.Equal(bill.RuledOut, []string{"fixed:g", "a"}) ||
		!strings.Contains(text, `3. "电费"，说明 "合同在她名下"，2026-12-27 那次还没记`) || !strings.Contains(text, `4. "水费"，2026-12-20 那次记了 8123 JPY`) {
		t.Errorf("固定支出的单据：%+v\n%s", bill, text)
	}
	if _, _, err := ask(); err == nil {
		t.Error("没交回判断应报错")
	}
}

// 消费时间照抄照片拍摄时间的，标成拿不准。
func TestSpentAtTakenFromThePhoto(t *testing.T) {
	photos := []Photo{{TakenAt: "2026-12-20T18:33:05"}, {TakenAt: "2026-12-20T18:34:10+09:00"}}
	for spent, want := range map[string]bool{"2026-12-20T18:33:05+09:00": true, "2026-12-20T09:34:10Z": true, "2026-12-20T18:33:00+09:00": false, "": false} {
		if got := takenFromPhoto(spent, photos); got != want {
			t.Errorf("%q：%v", spent, got)
		}
	}
}
