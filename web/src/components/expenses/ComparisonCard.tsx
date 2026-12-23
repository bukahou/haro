"use client";

// 和前几个月同期比：总数和每个分类各一句，算不算花多了、写什么都是服务端定的；花多了的标出来，下面列最大的几笔。focus 是点过来要看的那个分类。
import { useTranslations } from "next-intl";
import Link from "next/link";
import { useEffect, useRef } from "react";

import type { ExpenseComparedRow, ExpenseComparison } from "@/api/generated/model";
import { Card, Tag } from "@/components/ui";
import { useMoneyFormat, useTimeFormat } from "@/lib/format";

function Compared({ row, note, focused }: { row: ExpenseComparedRow; note: string; focused?: boolean }) {
  const t = useTranslations("expenses");
  const money = useMoneyFormat();
  const time = useTimeFormat();
  const box = useRef<HTMLLIElement>(null);
  useEffect(() => {
    if (focused) box.current?.scrollIntoView({ block: "center" });
  }, [focused]);
  return (
    <li ref={box} className={focused ? "focused" : undefined} aria-current={focused || undefined}>
      <div className="between" style={{ alignItems: "flex-start" }}>
        <span className="whitespace-pre-line">{note}</span>
        {row.over && <Tag tone="warn">{t("over")}</Tag>}
      </div>
      {(row.over || focused) && row.biggest.length > 0 && (
        <div className="biggest">
          <span className="cap">{t("biggest")}</span>
          {row.biggest.map((expense) => (
            <Link key={expense.expense_id} href={`/expenses/${expense.expense_id}`}>
              <span className="ell grow">{expense.merchant}</span>
              <span className="cap num shrink-0">{time.day(expense.spent_at)}</span>
              <span className="amount">{money(expense.total)}</span>
            </Link>
          ))}
        </div>
      )}
    </li>
  );
}

export function ComparisonCard({ comparison, focus }: { comparison: ExpenseComparison | null; focus: string | null }) {
  const t = useTranslations("expenses");
  return (
    <Card title={t("comparison")}>
      {!comparison && <p className="sub">{t("notComparable")}</p>}
      {comparison && (
        <ul className="compared">
          <Compared row={comparison.total} note={comparison.note} />
          {comparison.categories.map((row) => (
            <Compared key={row.category?.key ?? "none"} row={row} note={row.note} focused={focus !== null && row.category?.key === focus} />
          ))}
        </ul>
      )}
    </Card>
  );
}
