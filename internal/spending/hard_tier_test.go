package spending

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

func hardGuard(t *testing.T, limits Limits) (Ledger, *Guard, *HardTier) {
	t.Helper()
	ledger := WithAttribution(WithBookkeeping(openTestLedger(t), quietLogger), testAccountOf)
	limits.Currency = "JPY"
	guard := NewGuard(ledger, limits, fixedRates{}, quietLogger)
	guard.UseAccounts(testAccountOf, fakeCaps{})
	return ledger, guard, NewHardTier(guard, true)
}

func blockOf(err error) brain.TierBlock {
	var blocked *brain.TierError
	errors.As(err, &blocked)
	if blocked == nil {
		return ""
	}
	return blocked.Block
}

// 真正花钱的那一层自己守门：不是管理员的、关掉了的都不调用模型，不管是从哪里调用的。
func TestHardTierGuardsItself(t *testing.T) {
	_, _, tier := hardGuard(t, Limits{Monthly: jpy(100), HardMonthly: jpy(50)})
	inner := &replyModel{text: "难题的"}
	model := tier.Model(inner, quietLogger)
	ask := func(person string) error {
		for _, err := range model.StreamReply(forPerson(person), brain.ChatRequest{}) {
			if err != nil {
				return err
			}
		}
		return nil
	}
	if err := ask("主人"); err != nil || inner.calls != 1 {
		t.Fatalf("管理员：%v（%d 次）", err, inner.calls)
	}
	if err := ask("acct:abc"); blockOf(err) != brain.TierAdminOnly || inner.calls != 1 {
		t.Errorf("别的账号：%v（%d 次）", err, inner.calls)
	}
	tier.Close()
	if err := ask("主人"); blockOf(err) != brain.TierClosed || inner.calls != 1 || tier.Open() {
		t.Errorf("关掉以后：%v（%d 次）", err, inner.calls)
	}
}

// 难题的上限只看算在难题里的（不管用途、哪个模型），到了只停难题；口头提高每月总上限不提高它；总上限到了是另一种错误。
func TestHardMonthlyCap(t *testing.T) {
	ctx := context.Background()
	ledger, guard, tier := hardGuard(t, Limits{Monthly: jpy(100), HardMonthly: jpy(50), MonthlyRaise: jpy(1000)})
	hard := brain.WithTier(ctx, brain.TierHard)
	record := func(ctx context.Context, purpose Purpose, yen float64) {
		t.Helper()
		if err := ledger.Record(ctx, Charge{Purpose: purpose, Item: "llm:x", Cost: jpy(yen)}); err != nil {
			t.Fatal(err)
		}
	}
	record(ctx, PurposeChat, 45)
	record(hard, PurposeChat, 20)
	record(hard, PurposeResearch, 25) // 仔细的调查里 Haiku 的那部分也算难题
	if err := tier.AllowHard(ctx, "主人"); err != nil {
		t.Fatalf("还没到：%v", err)
	}
	record(hard, PurposeSearch, 5)
	err := tier.AllowHard(ctx, "主人")
	if blockOf(err) != brain.TierBudgetReached || errors.Is(err, brain.ErrMonthlyCapReached) {
		t.Errorf("难题到上限：%v", err)
	}
	if err := guard.AllowPaidLLM(ctx); err != nil {
		t.Errorf("日常照常：%v", err)
	}
	if _, err := guard.RaiseMonthlyCap(confirmedRaise("主人"), "主人"); err != nil {
		t.Fatal(err)
	}
	if err := tier.AllowHard(ctx, "主人"); blockOf(err) != brain.TierBudgetReached {
		t.Errorf("提高总上限不提高难题的：%v", err)
	}
	summary, err := guard.Summary(ctx)
	if err != nil || summary.Hard == nil || summary.Hard.Status != StatusReached || summary.Hard.Spent.Total.Amount != jpy(50) || summary.Hard.Cap != jpy(50) {
		t.Errorf("花费页的难题：%+v %v", summary.Hard, err)
	}
	if member, err := guard.SummaryFor(ctx, "abc"); err != nil || member.Hard != nil {
		t.Errorf("别的账号看不到难题：%+v %v", member.Hard, err)
	}

	_, _, other := hardGuard(t, Limits{Monthly: jpy(10), HardMonthly: jpy(5)}) // 两个都到了：说总的（日常也停了，换回日常没用）
	if err := other.guard.ledger.Record(hard, Charge{Purpose: PurposeChat, Item: "llm:x", Cost: jpy(10)}); err != nil {
		t.Fatal(err)
	}
	if err := other.AllowHard(ctx, "主人"); !errors.Is(err, brain.ErrMonthlyCapReached) || blockOf(err) != "" {
		t.Errorf("总上限到了：%v", err)
	}
}

// 被打断的那次：知道的照旧记，另外往多了估的算进上限的判断（每月、难题、每天的调查、账号的），花费里不含它；重启后还在。
func TestEstimatesCountTowardLimitsOnly(t *testing.T) {
	ledger, guard, tier := hardGuard(t, Limits{Monthly: jpy(400), HardMonthly: jpy(150), ResearchDaily: jpy(150)})
	guard.caps = fakeCaps{"abc": jpy(150)}
	pricing := Pricing{Models: map[string]TokenPrice{"opus": {InputUSDPerMillion: 1, OutputUSDPerMillion: 1}}} // 100 万 token = 1 美元 = 100 日元
	cut := streamScript{deltas: []brain.ReplyDelta{{Usage: &brain.ReplyUsage{PromptTokens: 500_000, Incomplete: true,
		Estimated: &brain.ReplyUsage{PromptTokens: 500_000, OutputTokens: 1_000_000}}}}, err: brain.ErrModelUnavailable}
	ask := func(ctx context.Context, purpose Purpose) {
		for range NewMeteredChatModel(cut, "opus", purpose, pricing, ledger, quietLogger).StreamReply(ctx, brain.ChatRequest{}) {
		}
	}
	hard := brain.WithTier(forPerson("主人"), brain.TierHard)
	ask(hard, PurposeResearch)
	totals, err := ledger.Total(t.Context(), time.Time{})
	if err != nil || spentJPY(totals) != 50 || totals.Estimated[money.USD] != 1_000_000 {
		t.Fatalf("知道的 50 日元、估的 1 美元：%+v %v", totals, err)
	}
	if err := tier.AllowHard(t.Context(), "主人"); blockOf(err) != brain.TierBudgetReached {
		t.Errorf("难题的上限要算上估的：%v", err)
	}
	if err := guard.AllowResearch(forPerson("主人")); !errors.Is(err, ErrOverBudget) {
		t.Errorf("每天的调查上限要算上估的：%v", err)
	}
	ask(forPerson("acct:abc"), PurposeChat)
	if err := guard.AllowPaidLLM(forPerson("acct:abc")); !errors.Is(err, ErrOverBudget) {
		t.Errorf("账号的上限要算上估的：%v", err)
	}
	summary, err := guard.Summary(t.Context())
	if err != nil || summary.Month.Total.Amount != jpy(100) || summary.Month.Estimated != jpy(200) || summary.Status != StatusOK {
		t.Errorf("花费页：花了 %v、另估 %v、%s %v", summary.Month.Total.Amount, summary.Month.Estimated, summary.Status, err)
	}
	ask(forPerson("主人"), PurposeChat)
	if err := guard.AllowPaidLLM(forPerson("主人")); !errors.Is(err, brain.ErrMonthlyCapReached) {
		t.Errorf("每月的上限要算上估的：%v", err)
	}
}
