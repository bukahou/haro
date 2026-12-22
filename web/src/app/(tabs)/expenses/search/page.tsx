"use client";

// 搜账目（后端在店名、明细的名称、说明里按文字找，加上意思上最像的几笔；不限月份，新的在前）。
import { Search } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter, useSearchParams } from "next/navigation";
import { Suspense, useCallback } from "react";

import { searchExpenses } from "@/api/generated/expenses/expenses";
import { ExpenseRow } from "@/components/expenses/ExpenseRow";
import { SearchField } from "@/components/SearchField";
import { Empty, Failure, Group, Loading, Page } from "@/components/ui";
import { useApi } from "@/lib/useApi";

function Results({ q }: { q: string }) {
  const t = useTranslations("expenses");
  const { data, error, loading } = useApi(useCallback(() => searchExpenses({ q }), [q]), { live: true });
  if (loading) return <Loading />;
  if (error) return <Failure message={error} />;
  if (!data?.length) return <Empty icon={Search}>{t("searchNone", { q })}</Empty>;
  return (
    <Group>
      {data.map((expense) => (
        <ExpenseRow key={expense.expense_id} expense={expense} withDate />
      ))}
    </Group>
  );
}

function SearchPanel() {
  const t = useTranslations("expenses");
  const router = useRouter();
  const q = useSearchParams().get("q")?.trim() ?? "";
  return (
    <Page title={t("searchTitle")} back="/expenses" sub={t("searchHint")}>
      <SearchField
        initial={q}
        placeholder={t("searchPlaceholder")}
        onSearch={(next) => router.replace(next ? `/expenses/search?${new URLSearchParams({ q: next }).toString()}` : "/expenses/search")}
      />
      {q && <Results key={q} q={q} />}
    </Page>
  );
}

export default function ExpenseSearchPage() {
  return (
    <Suspense>
      <SearchPanel />
    </Suspense>
  );
}
