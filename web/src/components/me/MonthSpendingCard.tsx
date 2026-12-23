"use client";

// 这个月的花费（概览、花费页共用）：合计、上限、还剩、进度、状态，难题那一档单独一块（都是后端算好的）。合计里没有估计的那部分，另写一句。
// 概览里整张卡是去花费页的链接。
import Link from "next/link";
import { useTranslations } from "next-intl";

import type { HardSpending, MonthSpending } from "@/api/generated/model";
import { Bar, MoneyAmount, Tag } from "@/components/ui";
import { useMoneyFormat } from "@/lib/format";

const statusTone = { ok: "accent", near: "warn", reached: "danger" } as const;

// 难题那一档：已经算在合计里，另有自己的上限；到了只停它。不是管理员、服务端没有这一档的没有这一块
function HardShare({ hard }: { hard: HardSpending }) {
  const t = useTranslations("spending");
  const money = useMoneyFormat();
  return (
    <div className="hard-share">
      <div className="between">
        <span className="b">{hard.label}</span>
        {hard.status !== "ok" && <Tag tone={statusTone[hard.status]}>{t(`hardStatus.${hard.status}`)}</Tag>}
      </div>
      <div className="flex flex-wrap items-baseline gap-x-2">
        <span className="amount">{money(hard.spent.total)}</span> {/* 换算的说明上面的合计已经写了 */}
        <span className="sub">
          / {t("cap")} {money(hard.cap)} · {t("remaining")} {money(hard.remaining)}
        </span>
      </div>
      <Bar ratio={hard.used_ratio} warn={hard.status !== "ok"} />
      <p className="cap">
        {t("hardIncluded")}
        {hard.estimated && ` · ${t("hardEstimated", { amount: money(hard.estimated) })}`}
      </p>
    </div>
  );
}

export function MonthSpendingCard({ month, href }: { month: MonthSpending; href?: string }) {
  const t = useTranslations("spending");
  const money = useMoneyFormat();
  const body = (
    <>
      <div className="between">
        <h2 className="m-0">{t("month")}</h2>
        <Tag tone={statusTone[month.status]}>{t(`status.${month.status}`)}</Tag>
      </div>
      <div className="mt-2 mb-2.5 flex flex-wrap items-baseline gap-x-2">
        <MoneyAmount total={month.spent} large />
        <span className="sub">
          {month.cap ? `/ ${t("cap")} ${money(month.cap)}` : t("noCap")}
          {month.remaining && ` · ${t("remaining")} ${money(month.remaining)}`}
        </span>
      </div>
      {month.used_ratio !== null && <Bar ratio={month.used_ratio} warn={month.status !== "ok"} />}
      {month.estimated_note && <p className="cap mt-2">{month.estimated_note}</p>}
      {month.can_raise && month.raise_amount && <p className="cap mt-2">{t("canRaise", { amount: money(month.raise_amount) })}</p>}
      {month.hard && <HardShare hard={month.hard} />}
    </>
  );
  return href ? (
    <Link className="card block text-ink no-underline" href={href}>
      {body}
    </Link>
  ) : (
    <div className="card">{body}</div>
  );
}
