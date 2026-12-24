"use client";

// 记账：一个月的账目（合计、和上个月比、按分类筛、按天列），刚读好直接入账的小票（能撤销）、还没入账的几张在顶上；能导出成表格。合计、换算都是后端算好的。
import { BarChart3, Camera, Download, Pencil, Receipt as ReceiptIcon, Repeat, Search } from "lucide-react";
import { useFormatter, useTranslations } from "next-intl";
import { useSearchParams } from "next/navigation";
import { Suspense, useCallback, useEffect, useMemo, useState } from "react";

import { fetchExpenseTable } from "@/api/expenseExport";
import { listExpenses, listReceipts, summarizeExpenses } from "@/api/generated/expenses/expenses";
import type { Expense } from "@/api/generated/model";
import { ExpenseRow } from "@/components/expenses/ExpenseRow";
import { MonthSwitch } from "@/components/expenses/month";
import { ReceiptCardView, useReceipt } from "@/components/expenses/ReceiptCard";
import { openDialog, showToast } from "@/components/overlay";
import { Banner, Button, Chip, Empty, Failure, Group, ListRow, Loading, MoneyAmount, Page } from "@/components/ui";
import { dateOfKey, dayKeyOf } from "@/lib/calendarDays";
import { useMoneyFormat } from "@/lib/format";
import { saveFile } from "@/lib/saveFile";
import { useApi } from "@/lib/useApi";
import { nextRead } from "@/stores/changes";
import { isReading, useReceipts } from "@/stores/receipts";

const loadReceipts = () => listReceipts();

// 在读的跟到读完（这一页开着的时候），画面上不占地方
function FollowReceipt({ receiptId }: { receiptId: string }) {
  useReceipt(receiptId);
  return null;
}

// 还没入账的有几张；看着它读好、直接入了账的，摆出来写明，能撤销
function OpenReceipts() {
  const t = useTranslations("expenses");
  const { data, reload } = useApi(loadReceipts, { live: true });
  const finished = useReceipts((state) => state.finished);
  const known = useReceipts((state) => state.known);
  useEffect(() => {
    if (data) useReceipts.getState().learn(data, nextRead());
  }, [data]);
  const receipts = (data ?? []).map((receipt) => known[receipt.receipt_id]?.receipt ?? receipt).filter((receipt) => receipt.status !== "confirmed");
  const parsing = receipts.filter(isReading);
  const settled = data ? data.filter(isReading).length - parsing.length : 0; // 有读完的了：重新读这份清单
  useEffect(() => {
    if (settled > 0) void reload();
  }, [settled, reload]);
  return (
    <>
      {finished.length > 0 && (
        <section className="mb-3 stack" style={{ gap: 8 }} aria-label={t("justFiled")}>
          {finished.map((id) => (
            <ReceiptCardView key={id} card={{ receipt_id: id, receipt: null, note: null }}>
              <Button small kind="plain" onClick={() => useReceipts.getState().dismiss(id)}>
                {t("gotIt")}
              </Button>
            </ReceiptCardView>
          ))}
        </section>
      )}
      {parsing.map((receipt) => (
        <FollowReceipt key={receipt.receipt_id} receiptId={receipt.receipt_id} />
      ))}
      {receipts.length > 0 && (
        <div className="mb-3">
          <Banner tone="accent" icon={ReceiptIcon}>
            <div className="between flex-wrap">
              <span>{t("openReceipts", { parsing: parsing.length, waiting: receipts.length - parsing.length })}</span>
              <Button small href="/expenses/new">
                {t("review")}
              </Button>
            </div>
          </Banner>
        </div>
      )}
    </>
  );
}

// 导出哪些：正在看的那个月，或者全部；没下载成的原因写在框里
function useExportDialog() {
  const t = useTranslations();
  const format = useFormatter();
  const download = async (month?: string) => {
    const { name, content } = await fetchExpenseTable(month);
    saveFile(content, name);
    showToast(t("expenses.export.done", { name }));
  };
  return (month: string) =>
    openDialog({
      title: t("expenses.export.title"),
      stacked: true,
      body: t("expenses.export.body"),
      buttons: [
        { label: t("expenses.export.month", { month: format.dateTime(dateOfKey(`${month}-01`), { year: "numeric", month: "long" }) }), run: () => download(month) },
        { label: t("expenses.export.all"), run: () => download() },
        { label: t("common.cancel"), kind: "plain" },
      ],
    });
}

function Ledger() {
  const t = useTranslations("expenses");
  const format = useFormatter();
  const money = useMoneyFormat();
  const openExport = useExportDialog();
  const query = useSearchParams(); // 从统计里点过来的：看哪个月、哪个分类的
  const [month, setMonth] = useState(query.get("month") ?? undefined); // 不带 = 服务端的这个月
  const [category, setCategory] = useState(query.get("category"));
  const summary = useApi(useCallback(() => summarizeExpenses(month ? { month } : undefined), [month]), { live: true });
  const shownMonth = month ?? summary.data?.month;
  const list = useApi(useCallback(() => listExpenses({ ...(month ? { month } : {}), ...(category ? { category } : {}) }), [month, category]), { live: true });
  const days = useMemo(() => {
    const groups = new Map<string, Expense[]>();
    for (const expense of list.data ?? []) {
      const day = dayKeyOf(new Date(expense.spent_at));
      groups.set(day, [...(groups.get(day) ?? []), expense]);
    }
    return [...groups.entries()];
  }, [list.data]);
  return (
    <Page
      title={t("title")}
      actions={
        <>
          <Button small href="/expenses/search" icon={Search}>
            {t("search")}
          </Button>
          <Button small href="/expenses/stats" icon={BarChart3}>
            {t("stats")}
          </Button>
          <Button small kind="solid" href="/expenses/new" icon={Camera}>
            {t("new")}
          </Button>
        </>
      }
    >
      <OpenReceipts />
      <div className="card">
        <div className="between">
          {shownMonth ? (
            <MonthSwitch
              month={shownMonth}
              onChange={(next) => {
                setMonth(next);
                setCategory(null);
              }}
            />
          ) : (
            <span />
          )}
          <Button small kind="plain" href="/expenses/manual" icon={Pencil}>
            {t("manual")}
          </Button>
        </div>
        {summary.data && (
          <div className="between items-end mt-2">
            <div className="grow">
              <MoneyAmount total={summary.data.total} large />
              <p className="cap">
                {t("count", { count: summary.data.count })} · {t("previous", { amount: money(summary.data.previous.total) })}
              </p>
              {summary.data.budget && <p className="cap whitespace-pre-line">{summary.data.budget.note}</p>}
            </div>
            <Button small kind="plain" onClick={() => shownMonth && openExport(shownMonth)} icon={Download}>
              {t("export.open")}
            </Button>
          </div>
        )}
        <Failure message={summary.error} />
      </div>
      <Group>
        <ListRow
          href="/expenses/fixed"
          icon={Repeat}
          title={t("fixedCosts")}
          sub={summary.data?.fixed_costs.by_currency.length ? t("fixedCostsRecorded", { amount: money(summary.data.fixed_costs.total) }) : t("fixedCostsSub")}
        />
      </Group>
      {summary.data && summary.data.categories.some((group) => group.key) && (
        <div className="wrap mt-3.5 mb-0.5">
          <Chip on={!category} onClick={() => setCategory(null)}>
            {t("all")}
          </Chip>
          {summary.data.categories
            .filter((group) => group.key)
            .map((group) => (
              <Chip key={group.key} on={category === group.key} onClick={() => setCategory(group.key ?? null)}>
                {group.name}
              </Chip>
            ))}
        </div>
      )}
      {list.loading && !list.data && (
        <div className="mt-3">
          <Loading />
        </div>
      )}
      <Failure message={list.error === summary.error ? null : list.error} />
      {list.data &&
        (days.length ? (
          days.map(([day, expenses]) => (
            <div key={day}>
              <div className="ledger-day">
                <span>{format.dateTime(dateOfKey(day), { month: "long", day: "numeric", weekday: "short" })}</span>
              </div>
              <div className="group">
                {expenses.map((expense) => (
                  <ExpenseRow key={expense.expense_id} expense={expense} />
                ))}
              </div>
            </div>
          ))
        ) : (
          <div className="mt-3">
            <Empty icon={ReceiptIcon}>
              <p>{t("empty")}</p>
              <div className="mt-3">
                <Button small href="/expenses/new">
                  {t("new")}
                </Button>
              </div>
            </Empty>
          </div>
        ))}
    </Page>
  );
}

export default function ExpensesPage() {
  return (
    <Suspense>
      <Ledger />
    </Suspense>
  );
}
