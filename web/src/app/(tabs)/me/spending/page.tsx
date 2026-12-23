"use client";

// 花费：haro 自己用掉的钱（大模型、搜索），和记的账是两回事。这个月、按用途分、今天的调查、盯着的和搜索额度。数都是后端算好的。
import { useTranslations } from "next-intl";

import { getSpending } from "@/api/generated/spending/spending";
import type { SpendingTodayResearch, SpendingTodayWatch } from "@/api/generated/model";
import { MonthSpendingCard } from "@/components/me/MonthSpendingCard";
import { Bar, Card, Failure, KV, KVRow, Loading, MoneyAmount, Page } from "@/components/ui";
import { useMoneyFormat } from "@/lib/format";
import { useApi } from "@/lib/useApi";

const loadSpending = () => getSpending();

// 今天花了多少；每天有上限的写上限和还剩多少
function DaySpending({ day }: { day: SpendingTodayResearch | SpendingTodayWatch }) {
  const t = useTranslations("spending");
  const money = useMoneyFormat();
  return (
    <>
      <MoneyAmount total={day.spent} />
      {day.cap && (
        <span className="cap">
          {t("cap")} {money(day.cap)}
          {day.remaining && ` · ${t("remaining")} ${money(day.remaining)}`}
        </span>
      )}
    </>
  );
}

export default function SpendingPage() {
  const t = useTranslations("spending");
  const { data, error, loading } = useApi(loadSpending);
  return (
    <Page title={t("title")} back="/me" sub={t("hint")}>
      {loading && <Loading />}
      <Failure message={error} />
      {data && (
        <>
          <MonthSpendingCard month={data.month} />
          <Card title={t("byPurpose")}>
            <div className="stack" style={{ gap: 10 }}>
              {data.by_purpose.map((purpose) => (
                <div key={purpose.purpose} className="cat-bar">
                  <span className="ell">{purpose.label}</span>
                  <Bar ratio={purpose.share} />
                  <MoneyAmount total={purpose.spent} />
                </div>
              ))}
            </div>
          </Card>
          <Card title={t("today")}>
            <KV>
              <KVRow label={t("research")}>
                <DaySpending day={data.today.research} />
              </KVRow>
              {data.today.watch && (
                <KVRow label={t("watch")}>
                  <DaySpending day={data.today.watch} />
                </KVRow>
              )}
              <KVRow label={t("search")}>
                {t("searchUsed", { used: data.today.search.used })}
                {data.today.search.cap != null && ` · ${t("searchCap", { cap: data.today.search.cap })}`}
              </KVRow>
            </KV>
          </Card>
        </>
      )}
    </Page>
  );
}
