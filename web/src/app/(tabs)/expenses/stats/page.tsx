"use client";

// 查账：一个月的合计（换算说明、上个月、固定支出）、每月总额、和前几个月同期比、按分类（占的比例由后端算好）、按店。
// ?month=&category= 是从「花多了」那一条点过来的：停在那个月、那个分类。
import { useTranslations } from "next-intl";
import Link from "next/link";
import { useRouter, useSearchParams } from "next/navigation";
import { Suspense, useCallback } from "react";

import { summarizeExpenses } from "@/api/generated/expenses/expenses";
import { BudgetCard } from "@/components/expenses/BudgetCard";
import { ComparisonCard } from "@/components/expenses/ComparisonCard";
import { MonthSwitch } from "@/components/expenses/month";
import { Bar, Card, Failure, Grid2, Loading, MoneyAmount, Page } from "@/components/ui";
import { useMoneyFormat } from "@/lib/format";
import { useApi } from "@/lib/useApi";

function ExpenseStats() {
  const t = useTranslations("expenses");
  const money = useMoneyFormat();
  const router = useRouter();
  const query = useSearchParams();
  const month = query.get("month") ?? undefined; // 不带 = 服务端的这个月
  const { data, error, loading, reload } = useApi(useCallback(() => summarizeExpenses(month ? { month } : undefined), [month]), { live: true });
  return (
    <Page title={t("stats")} back="/expenses">
      {loading && !data && <Loading />}
      <Failure message={error} />
      {data && (
        <>
          <div className="card">
            <MonthSwitch month={data.month} onChange={(next) => router.replace(`/expenses/stats?month=${next}`, { scroll: false })} />
            <div className="mt-2">
              <MoneyAmount total={data.total} large />
              <p className="cap">
                {t("count", { count: data.count })} · {t("previous", { amount: money(data.previous.total) })}
              </p>
              {data.fixed_costs.by_currency.length > 0 && (
                <p className="cap">
                  <Link href="/expenses/fixed" className="underline">
                    {t("fixedCostsPart", { amount: money(data.fixed_costs.total) })}
                  </Link>
                </p>
              )}
            </div>
          </div>
          <ComparisonCard comparison={data.comparison} focus={query.get("category")} />
          <BudgetCard budget={data.budget} currency={data.total.total.currency} onChanged={() => void reload()} />
          <div className="mt-3">
            <Grid2>
              <Card title={t("byCategory")}>
                {data.categories.length ? (
                  <div className="stack" style={{ gap: 10 }}>
                    {data.categories.map((group) => (
                      <div key={group.key ?? "none"} className="cat-bar">
                        {group.key ? (
                          <Link className="ell" href={`/expenses?${new URLSearchParams({ month: data.month, category: group.key }).toString()}`}>
                            {group.name}
                          </Link>
                        ) : (
                          <span className="ell">{group.name}</span>
                        )}
                        <Bar ratio={group.share} />
                        <span className="num sub">{money(group.total.total)}</span>
                      </div>
                    ))}
                  </div>
                ) : (
                  <p className="sub">{t("empty")}</p>
                )}
              </Card>
              <Card title={t("byMerchant")}>
                {data.merchants.length ? (
                  data.merchants.map((group) => (
                    <div key={group.name} className="row px-0 py-2" style={{ cursor: "default", minHeight: 0 }}>
                      <span className="grow ell">{group.name}</span>
                      <span className="cap">{t("count", { count: group.count })}</span>
                      <span className="amount">{money(group.total.total)}</span>
                    </div>
                  ))
                ) : (
                  <p className="sub">{t("empty")}</p>
                )}
              </Card>
            </Grid2>
          </div>
        </>
      )}
    </Page>
  );
}

export default function ExpenseStatsPage() {
  return (
    <Suspense>
      <ExpenseStats />
    </Suspense>
  );
}
