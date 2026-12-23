"use client";

// 列表里的一笔账：店名、分类、时间、付款方式、金额（原始币种）。按天分组的列表只写时刻；搜出来的跨月份，写日期和时刻（withDate）。
import { Pencil, Receipt as ReceiptIcon, Repeat } from "lucide-react";
import Link from "next/link";
import { useTranslations } from "next-intl";

import type { Expense } from "@/api/generated/model";
import { Ico } from "@/components/ui";
import { timeOf } from "@/lib/calendarDays";
import { useMoneyFormat, useTimeFormat } from "@/lib/format";

export function ExpenseRow({ expense, withDate }: { expense: Expense; withDate?: boolean }) {
  const t = useTranslations("expenses");
  const money = useMoneyFormat();
  const time = useTimeFormat();
  return (
    <Link className="row" href={`/expenses/${expense.expense_id}`}>
      <Ico icon={expense.has_image ? ReceiptIcon : expense.fixed_cost_id ? Repeat : Pencil} tone={expense.has_image || expense.fixed_cost_id ? "accent" : "neutral"} />
      <span className="grow">
        <span className="ell block">{expense.merchant}</span>
        <span className="cap">
          {expense.category?.name ?? t("uncategorized")} · {withDate ? time.dateTime(expense.spent_at) : timeOf(expense.spent_at)}
          {expense.payment_method && ` · ${expense.payment_method}`}
        </span>
      </span>
      <span className="amount">{money(expense.total)}</span>
    </Link>
  );
}
