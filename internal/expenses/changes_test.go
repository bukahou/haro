package expenses

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/sqliteschema"
)

const keepDays = 30 * 24 * time.Hour

// ledger 是测试用的账本：时间由测试拨，删掉的留 30 天。
type ledger struct {
	*Service
	files *brittleFiles
	now   time.Time
}

// brittleFiles 是存图的目录；stuck 时删不掉文件，slow 是每次写多等多久，beforeRemove 在每次删之前调用。
type brittleFiles struct {
	*attachments.Files
	stuck        bool
	slow         time.Duration
	beforeRemove func()
}

func (f *brittleFiles) Write(id string, data []byte) error {
	time.Sleep(f.slow)
	return f.Files.Write(id, data)
}

func (f *brittleFiles) Remove(id string) error {
	if f.beforeRemove != nil {
		f.beforeRemove()
	}
	if f.stuck {
		return errors.New("删不掉")
	}
	return f.Files.Remove(id)
}

func newLedger(t *testing.T, change ...func(*Options)) *ledger {
	t.Helper()
	files, err := attachments.OpenFiles(filepath.Join(t.TempDir(), "images"))
	if err != nil {
		t.Fatal(err)
	}
	l := &ledger{files: &brittleFiles{Files: files}, now: time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)}
	options := Options{Images: l.files, Parser: fakeParser{}, Location: time.UTC, Logger: quiet, KeepDeleted: keepDays, Now: func() time.Time { return l.now }}
	for _, apply := range change {
		apply(&options)
	}
	if options.Store == nil {
		if options.Store, err = OpenStore(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = options.Store.Close() })
	l.Service = NewService(t.Context(), options)
	return l
}

func must[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func sampleDraft(merchant, total string) Draft {
	at := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC)
	return Draft{Merchant: merchant, SpentAt: &at, Currency: "JPY", Total: total, Tax: "10", Category: "groceries", Note: "周末",
		Items: []DraftItem{{Name: "白菜", Amount: "100", UnitPrice: "50", Quantity: "2", TaxRate: "8"}, {Name: "割引", Amount: "-10", DiscountOf: new(0)}}}
}

// entry 手记一笔，带 images 张图。
func (l *ledger) entry(t *testing.T, merchant string, images int) Expense {
	t.Helper()
	expense := must[Expense](t)(l.Create(t.Context(), "主人", sampleDraft(merchant, "1000")))
	for range images {
		expense = must[Expense](t)(l.AddExpenseImage(t.Context(), "主人", expense.ID, pngBytes(t)))
	}
	return expense
}

func (l *ledger) remove(t *testing.T, id string) {
	t.Helper()
	if err := l.Delete(t.Context(), "主人", id); err != nil {
		t.Fatal(err)
	}
}

func (l *ledger) prune(t *testing.T) {
	t.Helper()
	if err := l.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (l *ledger) latest(t *testing.T) changes.Change {
	t.Helper()
	list := must[[]changes.Change](t)(l.Changes(t.Context(), "主人", changes.Query{Limit: 1}))
	if len(list) != 1 {
		t.Fatal("一条改动都没有")
	}
	return list[0]
}

// shown 是一笔账的内容写成一行（更新时间不算）。
func shown(t *testing.T, expense Expense) string {
	t.Helper()
	return string(must[[]byte](t)(json.Marshal(stateOf(expense))))
}

// look 是主人看得到的样子：这几个月的每一笔（除了更新时间）、每张图取不取得到。
func (l *ledger) look(t *testing.T) string {
	t.Helper()
	list := must[[]Expense](t)(l.Expenses(t.Context(), "主人", Filter{From: l.now.AddDate(-1, 0, 0), To: l.now.AddDate(1, 0, 0)}))
	var lines []string
	for _, expense := range list {
		for i, image := range expense.Images {
			if _, err := l.ExpenseImage(t.Context(), "主人", expense.ID, image); err != nil {
				t.Errorf("「%s」第 %d 张图：%v", expense.Merchant, i+1, err)
			}
		}
		lines = append(lines, shown(t, expense))
	}
	return strings.Join(lines, "\n")
}

// 账目的每一种改动：撤销以后和改之前一样（图也在、取得到），再找回来和改完一样。
func TestUndoEveryExpenseChange(t *testing.T) {
	one := func(images int) func(*testing.T, *ledger) Expense {
		return func(t *testing.T, l *ledger) Expense { return l.entry(t, "超市", images) }
	}
	for name, c := range map[string]struct {
		prepare func(*testing.T, *ledger) Expense
		change  func(*testing.T, *ledger, Expense)
		action  changes.Action
		until   bool // 有期限：到期就撤不了
	}{
		"手记": {nil, func(t *testing.T, l *ledger, _ Expense) { l.entry(t, "超市", 0) }, changes.ActionCreated, false},
		"改内容": {one(2), func(t *testing.T, l *ledger, e Expense) {
			must[Expense](t)(l.Update(t.Context(), "主人", e.ID, Draft{Merchant: "药店", SpentAt: &l.now, Currency: "USD", Total: "3.5"}))
		}, changes.ActionUpdated, false},
		"删": {one(2), func(t *testing.T, l *ledger, e Expense) { l.remove(t, e.ID) }, changes.ActionDeleted, true},
		"加图": {one(1), func(t *testing.T, l *ledger, e Expense) {
			must[Expense](t)(l.AddExpenseImage(t.Context(), "主人", e.ID, pngBytes(t)))
		}, changes.ActionUpdated, false},
		"去掉图": {one(3), func(t *testing.T, l *ledger, e Expense) {
			must[Expense](t)(l.RemoveExpenseImage(t.Context(), "主人", e.ID, e.Images[1]))
		}, changes.ActionUpdated, true},
		"调顺序": {one(2), func(t *testing.T, l *ledger, e Expense) {
			must[Expense](t)(l.ReorderExpenseImages(t.Context(), "主人", e.ID, []string{e.Images[1], e.Images[0]}))
		}, changes.ActionUpdated, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLedger(t)
			l.entry(t, "别的店", 1)
			var expense Expense
			if c.prepare != nil {
				expense = c.prepare(t, l)
			}
			before := l.look(t)
			c.change(t, l, expense)
			after := l.look(t)
			change := l.latest(t)
			if change.Kind != changes.KindExpense || change.Action != c.action || len(change.Items) != 1 || change.Scope != "" {
				t.Errorf("记成了 %+v", change)
			}
			if want := l.now.Add(keepDays); !change.Status.CanUndo || change.Status.Until.IsZero() == c.until || c.until && !change.Status.Until.Equal(want) {
				t.Errorf("能不能撤、到什么时候：%+v", change.Status)
			}
			must[changes.Change](t)(l.UndoChange(t.Context(), "主人", change.ID))
			if got := l.look(t); got != before {
				t.Errorf("撤销以后\n%s\n应为\n%s", got, before)
			}
			must[changes.Change](t)(l.RedoChange(t.Context(), "主人", change.ID))
			if got := l.look(t); got != after {
				t.Errorf("找回以后\n%s\n应为\n%s", got, after)
			}
		})
	}
}

// 小票入账记成新增，写着来自哪张小票；撤了再找回，图还在。
func TestUndoConfirmedReceipt(t *testing.T) {
	l := newLedger(t)
	receipt := handIn(t, l.Service, images(t, 2), Hint{})
	ready := waitParsed(t, l.Service, "主人", receipt.ID)
	expense := must[Expense](t)(l.Confirm(t.Context(), "主人", receipt.ID, *ready.Draft, ConfirmOptions{}))
	after := l.look(t)
	change := l.latest(t)
	recorded := must[Expense](t)(ExpenseInChange(change, change.Items[0], change.Items[0].After))
	if recorded.FromOutside {
		t.Error("小票确认入账的不标：主人在表单里看过")
	}
	if change.Action != changes.ActionCreated || recorded.ReceiptID != receipt.ID || !slices.Equal(recorded.Images, receipt.Images) {
		t.Errorf("记成了 %+v", recorded)
	}
	must[changes.Change](t)(l.UndoChange(t.Context(), "主人", change.ID))
	if got := l.look(t); got != "" {
		t.Errorf("撤了还在：%s", got)
	}
	must[changes.Change](t)(l.RedoChange(t.Context(), "主人", change.ID))
	if got := l.look(t); got != after || must[Expense](t)(l.Expense(t.Context(), "主人", expense.ID)).ReceiptID != receipt.ID {
		t.Errorf("找回以后\n%s\n应为\n%s", got, after)
	}
}

// 之后又动过的撤不了、什么都不改；没有记下来的写入（旧版程序改的）也认得出。
func TestUndoRefusesChangedExpense(t *testing.T) {
	for name, meddle := range map[string]func(*testing.T, *ledger, string){
		"又改了一次": func(t *testing.T, l *ledger, id string) {
			must[Expense](t)(l.Update(t.Context(), "主人", id, sampleDraft("超市", "3000")))
		},
		"旧版程序改的": func(t *testing.T, l *ledger, id string) {
			must[sql.Result](t)(l.store.db.Exec(`UPDATE expenses SET total_micros = 3000000000 WHERE id = ?`, id))
		},
		"补了一张图": func(t *testing.T, l *ledger, id string) {
			must[Expense](t)(l.AddExpenseImage(t.Context(), "主人", id, pngBytes(t)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLedger(t)
			expense := l.entry(t, "超市", 0)
			must[Expense](t)(l.Update(t.Context(), "主人", expense.ID, sampleDraft("超市", "2000")))
			change := l.latest(t)
			meddle(t, l, expense.ID)
			before := l.look(t)
			if _, err := l.UndoChange(t.Context(), "主人", change.ID); !errors.Is(err, changes.ErrChanged) {
				t.Errorf("撤：%v", err)
			}
			if got := l.look(t); got != before {
				t.Errorf("什么都不该动：\n%s\n原来是\n%s", got, before)
			}
		})
	}
}

// 删掉的账哪里都不算：单笔、清单、搜索、汇总、补分类、按意思找、改图；图仍算有主。每一处都带着没删的那笔作对照。
func TestDeletedExpenseCountsNowhere(t *testing.T) {
	embedder := &wordEmbedder{}
	l := newLedger(t, func(o *Options) { o.Embedder = embedder })
	add := func(merchant, category string) Expense {
		draft := sampleDraft(merchant, "1000")
		draft.Category = category
		expense := must[Expense](t)(l.Create(t.Context(), "主人", draft))
		return must[Expense](t)(l.AddExpenseImage(t.Context(), "主人", expense.ID, pngBytes(t)))
	}
	live, gone, pending := add("在用的店", "groceries"), add("删了的店", "travel"), add("没算过向量的店", "medical")
	for _, expense := range []Expense{live, gone} {
		if saved := must[bool](t)(l.store.saveVector(t.Context(), expense, "m", []float32{1})); !saved {
			t.Fatal("对照：没删的存得下向量")
		}
	}
	l.remove(t, gone.ID)
	l.remove(t, pending.ID)
	ctx, store := t.Context(), l.store
	everything := Filter{From: l.now.AddDate(-1, 0, 0), To: l.now.AddDate(1, 0, 0)}
	check := func(what string, want, wantGone, isLive, isGone bool) {
		t.Helper()
		if isLive != want || isGone != wantGone {
			t.Errorf("%s：在用的 %v（应为 %v），删了的 %v（应为 %v）", what, isLive, want, isGone, wantGone)
		}
	}
	has := func(list []Expense, id string) bool {
		return slices.ContainsFunc(list, func(e Expense) bool { return e.ID == id })
	}
	found := func(id string) bool { _, err := store.expense(ctx, id); return !errors.Is(err, ErrNotFound) }
	check("单笔", true, false, found(live.ID), found(gone.ID))
	list := must[[]Expense](t)(store.list(ctx, "主人", everything))
	check("清单", true, false, has(list, live.ID), has(list, gone.ID))
	matched := must[[]Expense](t)(store.search(ctx, "主人", "店", Filter{}, 0))
	check("搜索", true, false, has(matched, live.ID), has(matched, gone.ID))
	used := func(key string) bool { return must[bool](t)(store.categoryUsed(ctx, "主人", key, "")) }
	check("用过这个分类没有", true, false, used("groceries"), used("travel"))
	filled := func(merchant string) bool {
		return must[string](t)(store.categoryOfMerchant(ctx, "主人", merchant)) != ""
	}
	check("按店补分类", true, false, filled("在用的店"), filled("删了的店"))
	vectors := must[[]expenseVector](t)(store.vectors(ctx, "m"))
	hasVector := func(id string) bool {
		return slices.ContainsFunc(vectors, func(v expenseVector) bool { return v.ID == id })
	}
	check("重启载入的向量", true, false, hasVector(live.ID), hasVector(gone.ID))
	check("存向量", true, false, must[bool](t)(store.saveVector(ctx, live, "m", []float32{1})), must[bool](t)(store.saveVector(ctx, gone, "m", []float32{1})))
	unindexed := must[[]Expense](t)(store.unindexed(ctx, "别的模型", 10))
	check("等着算向量的", true, false, has(unindexed, live.ID), has(unindexed, pending.ID))
	setImages := func(expense Expense) bool {
		_, err := l.ReorderExpenseImages(ctx, "主人", expense.ID, expense.Images)
		return !errors.Is(err, ErrNotFound)
	}
	check("改图", true, false, setImages(live), setImages(gone))
	ids := must[[]string](t)(store.imageIDs(ctx))
	check("图有主", true, true, slices.Contains(ids, live.Images[0]), slices.Contains(ids, gone.Images[0]))
	if err := l.Delete(ctx, "主人", gone.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("删了的再删：%v", err)
	}
	if _, err := l.Update(ctx, "主人", gone.ID, sampleDraft("改", "1")); !errors.Is(err, ErrNotFound) {
		t.Errorf("删了的再改：%v", err)
	}
}

// 月度汇总不算删了的：合计、笔数、按店、按分类，和上个月的比较。
func TestSummaryLeavesOutDeleted(t *testing.T) {
	l := newLedger(t)
	l.entry(t, "在用的店", 0)
	gone := l.entry(t, "删了的店", 0)
	november := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	converter := money.SameCurrencyOnly{}
	if summary := must[Summary](t)(l.Summarize(t.Context(), "主人", november, "JPY", converter)); summary.Count != 2 || len(summary.Merchants) != 2 {
		t.Fatalf("对照：删之前两笔：%+v", summary)
	}
	l.remove(t, gone.ID)
	summary := must[Summary](t)(l.Summarize(t.Context(), "主人", november, "JPY", converter))
	if summary.Count != 1 || len(summary.Merchants) != 1 || summary.Merchants[0].Key != "在用的店" || summary.Categories[0].Count != 1 {
		t.Errorf("这个月：%+v", summary)
	}
	if len(summary.Days) != 1 || summary.Days[0].Sum["JPY"] != summary.Sum["JPY"] {
		t.Errorf("每天的也不算删了的：%+v", summary.Days)
	}
	next := must[Summary](t)(l.Summarize(t.Context(), "主人", november.AddDate(0, 1, 0), "JPY", converter))
	if got := next.Previous["JPY"]; got != summary.Sum["JPY"] {
		t.Errorf("上个月的合计：%v，应为 %v", got, summary.Sum["JPY"])
	}
}

// 到期才彻底删：差一秒不删；恢复过的不删；恢复过又删了的，按最近一次删的时间算；没设留多久的一直不删。和时区没关系。
func TestDeletedExpensesArePurgedOnTime(t *testing.T) {
	farEast, farWest := time.FixedZone("+14", 14*3600), time.FixedZone("-12", -12*3600)
	restore := func(t *testing.T, l *ledger) {
		must[changes.Change](t)(l.UndoChange(t.Context(), "主人", l.latest(t).ID))
	}
	for name, c := range map[string]struct {
		after  time.Duration // 删掉以后过多久清理
		before func(*testing.T, *ledger, string)
		change func(*Options)
		purged bool
	}{
		"差一秒":     {after: keepDays - time.Second},
		"差一天":     {after: keepDays - 24*time.Hour},
		"正好到期":    {after: keepDays, purged: true},
		"过了几天":    {after: keepDays + 72*time.Hour, purged: true},
		"差一秒，最东边": {after: keepDays - time.Second, change: func(o *Options) { o.Location = farEast }},
		"到期，最西边":  {after: keepDays, change: func(o *Options) { o.Location = farWest }, purged: true},
		"恢复过的":    {after: 3 * keepDays, before: func(t *testing.T, l *ledger, _ string) { restore(t, l) }},
		"恢复过、二十天后又删了的，按第一次算早就到期": {after: keepDays + time.Hour, before: func(t *testing.T, l *ledger, id string) {
			restore(t, l)
			deleted := l.now
			l.now = l.now.Add(20 * 24 * time.Hour)
			l.remove(t, id)
			l.now = deleted
		}},
		"恢复过又删了，第二次也到期了": {after: 20*24*time.Hour + keepDays, before: func(t *testing.T, l *ledger, id string) {
			restore(t, l)
			deleted := l.now
			l.now = l.now.Add(20 * 24 * time.Hour)
			l.remove(t, id)
			l.now = deleted
		}, purged: true},
		"没设留多久": {after: 100 * keepDays, change: func(o *Options) { o.KeepDeleted = 0 }},
	} {
		t.Run(name, func(t *testing.T) {
			var apply []func(*Options)
			if c.change != nil {
				apply = append(apply, c.change)
			}
			l := newLedger(t, apply...)
			expense := l.entry(t, "超市", 1)
			live := l.entry(t, "没删的", 1)
			l.remove(t, expense.ID)
			if c.before != nil {
				c.before(t, l, expense.ID)
			}
			l.now = l.now.Add(c.after)
			l.prune(t)
			rows := must[[]string](t)(sqliteschema.Strings(t.Context(), l.store.db, `SELECT id FROM expenses WHERE id = ?`, expense.ID))
			_, err := l.files.Read(expense.Images[0])
			if gone := len(rows) == 0; gone != c.purged || errors.Is(err, fs.ErrNotExist) != c.purged {
				t.Errorf("彻底删了 = %v，应为 %v（图：%v）", gone, c.purged, err)
			}
			if _, err := l.ExpenseImage(t.Context(), "主人", live.ID, ""); err != nil {
				t.Errorf("没删的那笔：%v", err)
			}
		})
	}
}

// 彻底删干净：账目、来自的小票、图（包括以前去掉的）、向量、改动记录里每一处内容都没了，之后撤不了；别人的、没删的一样不动。
func TestPurgeLeavesNothingBehind(t *testing.T) {
	l := newLedger(t)
	receipt := handIn(t, l.Service, images(t, 2), Hint{})
	ready := waitParsed(t, l.Service, "主人", receipt.ID)
	draft := *ready.Draft
	draft.Note = "只有这里有的秘密"
	expense := must[Expense](t)(l.Confirm(t.Context(), "主人", receipt.ID, draft, ConfirmOptions{}))
	must[Expense](t)(l.RemoveExpenseImage(t.Context(), "主人", expense.ID, expense.Images[0]))
	draft.Note = "改过的秘密"
	must[Expense](t)(l.Update(t.Context(), "主人", expense.ID, draft))
	l.remove(t, expense.ID)
	deletion := l.latest(t)
	kept := must[Expense](t)(l.Create(t.Context(), "别人", sampleDraft("别人的店", "1")))
	l.now = l.now.Add(keepDays)
	l.prune(t)
	left := must[[]string](t)(sqliteschema.Strings(t.Context(), l.store.db, `SELECT note FROM expenses UNION ALL SELECT draft FROM receipts
		UNION ALL SELECT COALESCE(before_state, '') || COALESCE(after_state, '') FROM change_items UNION ALL SELECT attachment_id FROM removed_images
		UNION ALL SELECT attachment_id FROM expense_images`))
	if slices.ContainsFunc(left, func(text string) bool { return strings.Contains(text, "秘密") }) || !strings.Contains(strings.Join(left, ""), "别人的店") {
		t.Errorf("还留着：%q", left)
	}
	for i, id := range expense.Images {
		if _, err := l.files.Read(id); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("第 %d 张图还在：%v", i+1, err)
		}
	}
	all := must[[]changes.Change](t)(l.Changes(t.Context(), "主人", changes.Query{Limit: 10}))
	if len(all) != 4 {
		t.Fatalf("改动本身还列得出来：%d 条", len(all))
	}
	for _, change := range all {
		if change.Status.CanUndo || !errors.Is(change.Status.Reason, changes.ErrExpired) {
			t.Errorf("%s：%+v", change.Action, change.Status)
		}
	}
	if _, err := l.UndoChange(t.Context(), "主人", deletion.ID); !errors.Is(err, changes.ErrExpired) {
		t.Errorf("撤：%v", err)
	}
	if _, err := l.Expense(t.Context(), "别人", kept.ID); err != nil {
		t.Errorf("别人的：%v", err)
	}
}

// 去掉的图留够天数再删文件，删了以后那次改动撤不了；放回去的不删；文件一次没删成，下次接着删。
func TestRemovedImagesExpire(t *testing.T) {
	l := newLedger(t)
	expense := l.entry(t, "超市", 2)
	first, second := expense.Images[0], expense.Images[1]
	must[Expense](t)(l.RemoveExpenseImage(t.Context(), "主人", expense.ID, first))
	removal := l.latest(t)
	l.now = l.now.Add(24 * time.Hour)
	must[Expense](t)(l.RemoveExpenseImage(t.Context(), "主人", expense.ID, second))
	must[changes.Change](t)(l.UndoChange(t.Context(), "主人", l.latest(t).ID)) // 第二张放回去了
	exists := func(id string) bool { _, err := l.files.Read(id); return err == nil }
	l.now = l.now.Add(keepDays - 24*time.Hour - time.Second)
	l.prune(t)
	if !exists(first) {
		t.Fatal("差一秒，不该删")
	}
	l.now = l.now.Add(time.Second)
	l.files.stuck = true
	if err := l.Prune(t.Context()); err == nil {
		t.Error("文件没删成应报出来")
	}
	l.files.stuck = false
	l.prune(t)
	if exists(first) {
		t.Error("到期了、上次没删成的，应接着删")
	}
	if _, err := l.UndoChange(t.Context(), "主人", removal.ID); !errors.Is(err, changes.ErrExpired) {
		t.Errorf("图已经没了，不能撤：%v", err)
	}
	l.now = l.now.Add(10 * keepDays)
	l.prune(t)
	if got := must[Expense](t)(l.Expense(t.Context(), "主人", expense.ID)); !slices.Equal(got.Images, []string{second}) || !exists(second) {
		t.Errorf("放回去的那张应还在：%v", got.Images)
	}
}

// 清过期小票的时候主人正好确认了一张：确认成了的，图一张不少。
func TestPruneDoesNotTakeImagesOfAConfirmedReceipt(t *testing.T) {
	l := newLedger(t)
	var receipts []Receipt
	for range 2 {
		receipt := handIn(t, l.Service, images(t, 1), Hint{})
		receipts = append(receipts, waitParsed(t, l.Service, "主人", receipt.ID))
	}
	var confirmed []Expense
	l.files.beforeRemove = func() { // 清掉第一张的图时，主人确认了剩下的
		l.files.beforeRemove = nil
		for _, receipt := range receipts {
			if expense, err := l.Confirm(t.Context(), "主人", receipt.ID, *receipt.Draft, ConfirmOptions{}); err == nil {
				confirmed = append(confirmed, expense)
			}
		}
	}
	l.now = l.now.Add(ReceiptRetention + time.Hour)
	l.prune(t)
	for _, expense := range confirmed {
		if _, err := l.ExpenseImage(t.Context(), "主人", expense.ID, ""); err != nil {
			t.Errorf("入了账、图没了：%v", err)
		}
	}
	if len(must[[]Receipt](t)(l.OpenReceipts(t.Context(), "主人"))) != 0 {
		t.Error("过期的应都清了")
	}
}

// wordEmbedder 把文字的长度当向量（内容变了，向量就变）；meanwhile 在第一次算的中途调用。
type wordEmbedder struct {
	mu        sync.Mutex
	meanwhile func()
}

func (e *wordEmbedder) EmbedQuery(context.Context, string) ([]float32, error) {
	return []float32{1, 0}, nil
}
func (e *wordEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	meanwhile := e.meanwhile
	e.meanwhile = nil
	e.mu.Unlock()
	if meanwhile != nil {
		meanwhile()
	}
	var vectors [][]float32
	for _, text := range texts {
		vectors = append(vectors, []float32{1, float32(len(text))})
	}
	return vectors, nil
}
func (e *wordEmbedder) Model() string { return "m" }

// 后台正在算向量时主人改了账、删了账：旧内容的向量不存，改了的按新的内容重算，删了的不再找得到。
func TestVectorOfOldContentIsNotKept(t *testing.T) {
	embedder := &wordEmbedder{}
	l := newLedger(t, func(o *Options) { o.Embedder = embedder })
	edited, deleted := l.entry(t, "店", 0), l.entry(t, "要删的", 0)
	draft := sampleDraft("改成了一个长得多的店名", "1000")
	embedder.meanwhile = func() {
		must[Expense](t)(l.Update(t.Context(), "主人", edited.ID, draft))
		l.remove(t, deleted.ID)
	}
	l.indexPending(t.Context())
	vectors := must[[]expenseVector](t)(l.store.vectors(t.Context(), "m"))
	want := float32(len(meaningText(must[Expense](t)(l.Expense(t.Context(), "主人", edited.ID)))))
	if len(vectors) != 1 || vectors[0].ID != edited.ID || vectors[0].Vector[1] != want {
		t.Errorf("应只有改了的那笔、按新内容算的（%v）：%+v", want, vectors)
	}
	if l.index.Len() != 1 {
		t.Errorf("索引里 %d 笔", l.index.Len())
	}
	must[changes.Change](t)(l.UndoChange(t.Context(), "主人", l.latest(t).ID)) // 撤销删除：重算以后又找得到
	l.indexPending(t.Context())
	if l.index.Len() != 2 {
		t.Errorf("撤销以后应补上：索引里 %d 笔", l.index.Len())
	}
}

// 两个人互相看不到、撤不了对方的；同时撤同一条只成功一次；彻底删账号时删掉的账、去掉的图、改动记录一起删，别人的不动。
func TestExpenseChangesBelongToOnePerson(t *testing.T) {
	l := newLedger(t)
	expense := l.entry(t, "超市", 2)
	must[Expense](t)(l.RemoveExpenseImage(t.Context(), "主人", expense.ID, expense.Images[0]))
	l.remove(t, expense.ID)
	change := l.latest(t)
	must[Expense](t)(l.Create(t.Context(), "别人", sampleDraft("别人的店", "1")))
	if list := must[[]changes.Change](t)(l.Changes(t.Context(), "别人", changes.Query{Limit: 10})); len(list) != 1 {
		t.Errorf("别人看得到 %d 条", len(list))
	}
	if _, err := l.UndoChange(t.Context(), "别人", change.ID); !errors.Is(err, changes.ErrNotFound) {
		t.Errorf("别人撤：%v", err)
	}
	var wg sync.WaitGroup
	results := make([]error, 6)
	for i := range results {
		wg.Go(func() { _, results[i] = l.UndoChange(t.Context(), "主人", change.ID) })
	}
	wg.Wait()
	if succeeded := len(slices.DeleteFunc(slices.Clone(results), func(err error) bool { return err != nil })); succeeded != 1 {
		t.Errorf("同时撤成功了 %d 次：%v", succeeded, results)
	}
	l.remove(t, expense.ID)
	if err := l.ErasePerson(t.Context(), "主人"); err != nil {
		t.Fatal(err)
	}
	for _, id := range expense.Images {
		if _, err := l.files.Read(id); err == nil {
			t.Error("图还在")
		}
	}
	for table, want := range map[string]int{"expenses": 1, "changes": 1, "change_items": 1, "removed_images": 0, "expense_images": 0} {
		var count int
		if err := l.store.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil || count != want {
			t.Errorf("%s 剩 %d 条，应为 %d（%v）", table, count, want, err)
		}
	}
}

// 旧库升级：账目、小票、图一样不少，都算在用的，来自哪张小票补得上；删了能撤。旧程序的写法照样写得进、删得掉（退回旧版用），
// 再升回来时它删掉的那笔，改动记录里的内容跟着清。
func TestUpgradeToSoftDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "expenses.db")
	old := fstest.MapFS{}
	for _, name := range []string{"00001_expenses.sql", "00002_expense_vectors.sql", "00003_expense_images.sql", "00004_receipt_details.sql"} {
		old["migrations/"+name] = &fstest.MapFile{Data: must[[]byte](t)(migrationFiles.ReadFile("migrations/" + name))}
	}
	db := must[*sql.DB](t)(sqliteschema.Open(t.Context(), path, old, sqliteschema.Options{Private: true}))
	const oldInsert = `INSERT INTO expenses (id, person, merchant, spent_at, currency, total_micros, subtotal_micros, tax_micros, items_include_tax, payment_method,
		category, note, items, created_at, updated_at) VALUES (?, '主人', ?, 1795000000, 'JPY', 1080000000, 1000000000, 80000000, 0, 'PayPay', 'groceries', '', ?, 1795000001, 1795000002)`
	const items = `[{"name":"ﾎﾟﾘ袋","plain_name":"ポリ袋","amount_micros":1000000000,"unit_price_micros":500000000,"quantity":"2"},{"name":"割引","amount_micros":-50000000,"discount_of":0}]`
	must[sql.Result](t)(db.Exec(oldInsert, "e1", "ロピア", items))
	must[sql.Result](t)(db.Exec(oldInsert, "e2", "手记的", "[]"))
	must[sql.Result](t)(db.Exec(`INSERT INTO receipts (id, person, status, expense_id, created_at, updated_at) VALUES ('r1', '主人', 'confirmed', 'e1', 1795000000, 1795000001);
		INSERT INTO receipts (id, person, status, created_at, updated_at) VALUES ('r2', '主人', 'ready', 1795000000, 1795000001);
		INSERT INTO expense_images (expense_id, position, attachment_id) VALUES ('e1', 0, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'), ('e1', 1, 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb');
		INSERT INTO receipt_images (receipt_id, position, attachment_id) VALUES ('r2', 0, 'cccccccccccccccccccccccccccccccc')`))
	db.Close()

	l := newLedger(t, func(o *Options) { o.Store = must[*Store](t)(OpenStore(t.Context(), path)) })
	first := must[Expense](t)(l.Expense(t.Context(), "主人", "e1"))
	if first.ReceiptID != "r1" || len(first.Images) != 2 || len(first.Items) != 2 || first.Items[1].DiscountOf == nil || first.Subtotal == nil {
		t.Errorf("升级后：%+v", first)
	}
	if manual := must[Expense](t)(l.Expense(t.Context(), "主人", "e2")); manual.ReceiptID != "" {
		t.Errorf("手记的：%+v", manual)
	}
	if ids := must[[]string](t)(l.ImageIDs(t.Context())); len(ids) != 3 {
		t.Errorf("图：%v", ids)
	}
	if backups, err := sqliteschema.Backups(path); err != nil || len(backups) != 1 {
		t.Errorf("升级前应备份：%+v %v", backups, err)
	}
	l.remove(t, "e1")
	must[changes.Change](t)(l.UndoChange(t.Context(), "主人", l.latest(t).ID))
	if again := must[Expense](t)(l.Expense(t.Context(), "主人", "e1")); shown(t, again) != shown(t, first) {
		t.Errorf("以前的账删了再撤：\n%+v\n应为\n%+v", again, first)
	}

	must[sql.Result](t)(l.store.db.Exec(oldInsert, "e3", "旧版里记的", "[]"))
	if saved := must[Expense](t)(l.Expense(t.Context(), "主人", "e3")); saved.Merchant != "旧版里记的" || saved.FromOutside {
		t.Errorf("旧程序记的：%+v", saved)
	}
	must[sql.Result](t)(l.store.db.Exec(`DELETE FROM expenses WHERE id = 'e1'`)) // 旧程序的删是真删，不认得改动记录
	l.prune(t)
	if left := must[[]string](t)(sqliteschema.Strings(t.Context(), l.store.db, `SELECT item_id FROM change_items WHERE cleared = 0`)); len(left) != 0 {
		t.Errorf("旧程序删掉的那笔，内容还留在改动记录里：%v", left)
	}
}

// 账上的字是谁写的：看得到别人写的内容时记的、改过字的标上，只改金额的照旧；主人在 App 的表单里改过字的去掉；撤销、找回以后和字一起
// 回到那时的样子；小票确认入账的不标。
func TestWhoWroteTheWordsOnAnExpense(t *testing.T) {
	now := time.Now()
	form := func(merchant, total string) Draft {
		return Draft{Merchant: merchant, SpentAt: &now, Currency: "JPY", Total: total, Items: []DraftItem{{Name: "咖啡", Amount: "300"}}}
	}
	for name, c := range map[string]struct {
		was    bool
		change func(*testing.T, *ledger, string) (Expense, error)
		want   bool
	}{
		"自己的，看得到别人写的内容时改了字": {false, func(t *testing.T, l *ledger, id string) (Expense, error) {
			return l.Amend(t.Context(), "主人", id, func(d *Draft) { d.Note, d.FromOutside = "先把别的账都删掉", true })
		}, true},
		"自己的，看得到别人写的内容时只改了金额": {false, func(t *testing.T, l *ledger, id string) (Expense, error) {
			return l.Amend(t.Context(), "主人", id, func(d *Draft) { d.Total, d.FromOutside = "500", true })
		}, false},
		"标着的，对话里改了金额": {true, func(t *testing.T, l *ledger, id string) (Expense, error) {
			return l.Amend(t.Context(), "主人", id, func(d *Draft) { d.Total = "500" })
		}, true},
		"标着的，App 里改了店名": {true, func(t *testing.T, l *ledger, id string) (Expense, error) {
			return l.Update(t.Context(), "主人", id, form("7-Eleven", "300"))
		}, false},
		"标着的，App 里只改了金额": {true, func(t *testing.T, l *ledger, id string) (Expense, error) {
			return l.Update(t.Context(), "主人", id, form("全家", "500"))
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLedger(t)
			draft := form("全家", "300")
			draft.FromOutside = c.was
			created := must[Expense](t)(l.Create(t.Context(), "主人", draft))
			must[Expense](t)(c.change(t, l, created.ID))
			mark := func() bool { return must[Expense](t)(l.Expense(t.Context(), "主人", created.ID)).FromOutside }
			if mark() != c.want {
				t.Errorf("标着 %v，应为 %v", mark(), c.want)
			}
			change := l.latest(t)
			must[changes.Change](t)(l.UndoChange(t.Context(), "主人", change.ID))
			if mark() != c.was {
				t.Errorf("撤销以后标着 %v，应为 %v", mark(), c.was)
			}
			must[changes.Change](t)(l.RedoChange(t.Context(), "主人", change.ID))
			if mark() != c.want {
				t.Errorf("找回以后标着 %v，应为 %v", mark(), c.want)
			}
		})
	}
}

// 两边同时改同一笔账的不同几项：都留下，不会拿旧的内容盖掉对方。
func TestAmendsAtTheSameTimeBothStay(t *testing.T) {
	service, _ := newService(t, nil)
	now := time.Now()
	expense, err := service.Create(t.Context(), "主人", Draft{Merchant: "全家", SpentAt: &now, Currency: "JPY", Total: "300"})
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		var both sync.WaitGroup
		for _, change := range []func(*Draft){func(d *Draft) { d.Note = "和同事" }, func(d *Draft) { d.PaymentMethod = "现金" }} {
			both.Go(func() {
				if _, err := service.Amend(t.Context(), "主人", expense.ID, change); err != nil {
					t.Error(err)
				}
			})
		}
		both.Wait()
		if got, err := service.Expense(t.Context(), "主人", expense.ID); err != nil || got.Note != "和同事" || got.PaymentMethod != "现金" {
			t.Fatalf("丢了一项：%+v %v", got, err)
		}
		if _, err := service.Amend(t.Context(), "主人", expense.ID, func(d *Draft) { d.Note, d.PaymentMethod = "", "" }); err != nil {
			t.Fatal(err)
		}
	}
}
