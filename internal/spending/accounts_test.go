package spending

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/money"
)

// testAccountOf 是测试里的「人 → 账号」：「acct:<编号>」的人是那个账号，别的都是管理员的（空）。
func testAccountOf(person string) string {
	id, _ := strings.CutPrefix(person, "acct:")
	if id == person {
		return ""
	}
	return id
}

// fakeCaps 是每个账号的月上限。
type fakeCaps map[string]money.Amount

func (c fakeCaps) MonthlyCapOf(_ context.Context, account string) (money.Amount, error) {
	return c[account], nil
}

// closedAccounts 是停用了、注销了的账号。
var errClosed = errors.New("账号正在注销")

func (c fakeCaps) ClosedReason(_ context.Context, account string) (error, error) {
	switch account {
	case "closing":
		return errClosed, nil
	case "unreadable":
		return nil, errors.New("账号库读不出")
	}
	return nil, nil
}

// 停用、注销了的账号后台的整理也停下：记成平常的一行，不说账本坏了；账号真的读不出才是错误。
func TestClosedAccountIsNotAnOutage(t *testing.T) {
	ledger, err := OpenLedger(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	guard := NewGuard(ledger, Limits{Currency: "JPY", Monthly: jpy(1000)}, fixedRates{}, quietLogger)
	guard.UseAccounts(testAccountOf, fakeCaps{})
	for person, want := range map[string]struct {
		level  string
		closed bool
	}{"acct:closing": {"level=INFO", true}, "acct:unreadable": {"level=ERROR", false}} {
		var log strings.Builder
		model := NewBudgetedChatModel(braintest.NewModel(t), guard, slog.New(slog.NewTextHandler(&log, nil)))
		var failed error
		for _, err := range model.StreamReply(forPerson(person), brain.ChatRequest{}) {
			failed = errors.Join(failed, err)
		}
		if errors.Is(failed, brain.ErrAccountClosed) != want.closed || failed == nil || !strings.Contains(log.String(), want.level) || want.closed && strings.Contains(log.String(), "账本") {
			t.Errorf("%s：%v，日志 %s", person, failed, log.String())
		}
	}
}

// 正在注销的账号不再花钱；彻底删掉以后，它花过的钱改记到「注销了的账号」名下：每月总额不变，按它的编号查不到，别人的不动；还没写进账本的那几笔一样。
func TestClosedAccounts(t *testing.T) {
	ctx := context.Background()
	inner, err := OpenLedger(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	broken := &flakyLedger{Ledger: inner}
	ledger := WithAttribution(WithBookkeeping(broken, quietLogger), testAccountOf)
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.Local)
	guard := NewGuard(ledger, Limits{Currency: "JPY", Monthly: jpy(1000)}, fixedRates{}, quietLogger)
	guard.now = func() time.Time { return now }
	guard.UseAccounts(testAccountOf, fakeCaps{})
	for person, want := range map[string]error{"acct:closing": errClosed, "acct:a": nil, "主人": nil} {
		if err := guard.AllowPaidLLM(forPerson(person)); !errors.Is(err, want) || (err == nil) != (want == nil) {
			t.Errorf("%s：%v，应是 %v", person, err, want)
		}
	}
	spend := func(person string, yen float64) {
		_ = ledger.Record(forPerson(person), Charge{At: now, Purpose: PurposeChat, Item: "llm:x", Cost: jpy(yen)})
	}
	spend("acct:closing", 120)
	spend("acct:a", 30)
	spend("主人", 7)
	broken.failing.Store(true)
	spend("acct:closing", 5) // 写不进，留在内存里
	if err := ledger.ForgetAccount(ctx, "closing"); err != nil {
		t.Fatal(err)
	}
	broken.failing.Store(false)
	since := now.Add(-time.Hour)
	for account, want := range map[string]string{"closing": "0 JPY", "a": "30 JPY", "": "7 JPY", ClosedAccount: "125 JPY"} {
		if err := ledger.FlushPending(ctx); err != nil {
			t.Fatal(err)
		}
		totals, err := ledger.AccountTotal(ctx, account, since)
		sum, _ := guard.inDefault(totals.Counted())
		if err != nil || sum.Rounded()+" JPY" != want {
			t.Errorf("%q：%s %v，应是 %s", account, sum.Rounded(), err, want)
		}
	}
	whole, err := ledger.Total(ctx, since)
	if sum, _ := guard.inDefault(whole.Counted()); err != nil || sum.Rounded() != "162" {
		t.Errorf("总额不变：%s %v", sum.Rounded(), err)
	}
	if err := ledger.ForgetAccount(ctx, ""); err == nil {
		t.Error("管理员的不能改记")
	}
}

func forPerson(person string) context.Context {
	return brain.WithBillingPerson(context.Background(), person)
}

// 记账按 ctx 里标的人记上账号（没标的、管理员的人记成空）；按账号合计只算那个账号，全部合计照旧是所有账号一起。
func TestAttribution(t *testing.T) {
	inner, err := OpenLedger(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	ledger := WithAttribution(inner, testAccountOf)
	now := time.Now()
	for person, cost := range map[string]float64{"acct:a": 10, "acct:b": 20, "主人": 30, "": 40} {
		if err := ledger.Record(forPerson(person), Charge{At: now, Purpose: PurposeChat, Item: "llm:x", Cost: jpy(cost)}); err != nil {
			t.Fatal(err)
		}
	}
	since := now.Add(-time.Minute)
	for account, want := range map[string]float64{"a": 10, "b": 20, "": 70} {
		if got, err := ledger.AccountTotal(context.Background(), account, since); err != nil || spentJPY(got) != want {
			t.Errorf("账号 %q：%v %v", account, spentJPY(got), err)
		}
	}
	if got, _ := ledger.Total(context.Background(), since); spentJPY(got) != 100 {
		t.Errorf("全部：%v", spentJPY(got))
	}
}

// 账号到了自己的月上限：这个账号不放行（念「管理员定的上限」，不进口头提高），别的账号、管理员照常；
// 汇总按账号给（这个账号自己的、它的上限）。
func TestAccountMonthlyCap(t *testing.T) {
	inner, err := OpenLedger(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	ledger := WithAttribution(inner, testAccountOf)
	november := time.Date(2026, 11, 21, 12, 0, 0, 0, time.Local)
	guard := NewGuard(ledger, Limits{Currency: "JPY", Monthly: jpy(1000), MonthlyRaise: jpy(50)}, fixedRates{}, quietLogger)
	guard.now = func() time.Time { return november }
	guard.UseAccounts(testAccountOf, fakeCaps{"a": jpy(100)})
	if err := ledger.Record(forPerson("acct:a"), Charge{At: november, Purpose: PurposeChat, Item: "llm:x", Cost: jpy(120)}); err != nil {
		t.Fatal(err)
	}
	err = guard.AllowPaidLLM(forPerson("acct:a"))
	var spoken brain.SpokenError
	if !errors.Is(err, ErrOverBudget) || errors.Is(err, brain.ErrMonthlyCapReached) || !errors.As(err, &spoken) {
		t.Fatalf("账号到了上限：%v", err)
	}
	if key, values := spoken.Phrase(); key != brain.PhraseOverAccountMonthly || values["limit"] != "100" || values["spent"] != "120" {
		t.Errorf("念的那句：%s %v", key, values)
	}
	for _, person := range []string{"acct:b", "主人"} {
		if err := guard.AllowPaidLLM(forPerson(person)); err != nil {
			t.Errorf("%s 不受影响：%v", person, err)
		}
	}
	summary, err := guard.SummaryFor(context.Background(), "a")
	if err != nil || summary.Status != StatusReached || summary.MonthCap != jpy(100) || summary.Month.Total.Amount != jpy(120) || summary.CanRaise {
		t.Errorf("账号的汇总：%+v %v", summary, err)
	}
	if spent, _ := guard.AccountSpent(context.Background(), ""); spent.Total.Amount.Micros != 0 {
		t.Errorf("管理员自己没花：%+v", spent)
	}
	if global, _ := guard.SummaryFor(context.Background(), ""); global.Month.Total.Amount != jpy(120) || !global.CanRaise {
		t.Errorf("管理员看全局的：%+v", global)
	}
}

// 全局的上限到了：管理员听到能口头提高；别的账号只听到到了上限（不进「要不要提高」），也提高不了；
// 全局的额度提醒只告诉管理员。
func TestGlobalCapIsAdminOnly(t *testing.T) {
	inner, err := OpenLedger(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	ledger := WithAttribution(inner, testAccountOf)
	november := time.Date(2026, 11, 21, 12, 0, 0, 0, time.Local)
	guard := NewGuard(ledger, Limits{Currency: "JPY", Monthly: jpy(100), MonthlyRaise: jpy(50), WarnRatio: 0.5}, fixedRates{}, quietLogger)
	guard.now = func() time.Time { return november }
	guard.UseAccounts(testAccountOf, fakeCaps{})
	if err := ledger.Record(forPerson("acct:a"), Charge{At: november, Purpose: PurposeChat, Item: "llm:x", Cost: jpy(60)}); err != nil {
		t.Fatal(err)
	}
	if err := guard.AllowPaidLLM(forPerson("acct:a")); err != nil {
		t.Fatal(err)
	}
	if brief := guard.Brief("acct:a"); len(brief.Lines) != 0 {
		t.Errorf("别的账号不听全局的提醒：%v", brief.Lines)
	}
	if brief := guard.Brief("主人"); len(brief.Lines) != 1 {
		t.Errorf("管理员听提醒：%v", brief.Lines)
	}
	if err := ledger.Record(forPerson("acct:a"), Charge{At: november, Purpose: PurposeChat, Item: "llm:x", Cost: jpy(60)}); err != nil {
		t.Fatal(err)
	}
	var spoken brain.SpokenError
	if err := guard.AllowPaidLLM(forPerson("acct:a")); errors.Is(err, brain.ErrMonthlyCapReached) || !errors.As(err, &spoken) {
		t.Errorf("别的账号：%v", err)
	} else if key, _ := spoken.Phrase(); key != brain.PhraseOverMonthlyBudget {
		t.Errorf("别的账号念的：%s", key)
	}
	if err := guard.AllowPaidLLM(forPerson("主人")); !errors.Is(err, brain.ErrMonthlyCapReached) {
		t.Errorf("管理员能提高：%v", err)
	}
	if _, err := guard.RaiseMonthlyCap(confirmedRaise("acct:a"), "acct:a"); err == nil {
		t.Error("别的账号不能提高全局的上限")
	}
}
