"use client";

// 一笔账：合计、时间、分类、付款、说明、明细、原图（几张，能加、去掉、调顺序：入账了的不重新读，金额照旧手改）；
// 能改、能删。删掉的账、去掉的图都能撤销，过了服务端定的天数才彻底删。
import clsx from "clsx";
import { Pencil, Repeat, Trash2 } from "lucide-react";
import { useFormatter, useTranslations } from "next-intl";
import { useParams, useRouter } from "next/navigation";
import { useCallback, useState } from "react";

import {
  addExpenseImage,
  deleteExpense,
  getExpense,
  getExpenseImageById,
  removeExpenseImage,
  reorderExpenseImages,
} from "@/api/generated/expenses/expenses";
import type { Expense } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { useUndoToast } from "@/components/changes/useUndoToast";
import { AskHaro } from "@/components/chat/AskHaro";
import { ImageStrip, moved } from "@/components/expenses/ImageStrip";
import { confirmDialog, showToast } from "@/components/overlay";
import {
  Banner,
  Button,
  Card,
  Empty,
  Failure,
  KV,
  KVRow,
  Loading,
  Page,
} from "@/components/ui";
import { timeOf } from "@/lib/calendarDays";
import { useMoneyFormat } from "@/lib/format";
import { useApi } from "@/lib/useApi";
import { useClientConfig } from "@/stores/clientConfig";

function ExpenseView({ initial }: { initial: Expense }) {
  const t = useTranslations();
  const format = useFormatter();
  const money = useMoneyFormat();
  const router = useRouter();
  const showWithUndo = useUndoToast();
  const keepDays = useClientConfig((state) => state.config?.limits.expense_keep_deleted_days); // null = 一直留着
  const [expense, setExpense] = useState(initial);
  const [busy, setBusy] = useState(false);
  const loadImage = useCallback(
    (imageId: string) => getExpenseImageById(initial.expense_id, imageId),
    [initial.expense_id],
  );
  const changeImages = async (
    change: () => Promise<Expense>,
    changed?: () => void,
  ) => {
    setBusy(true);
    try {
      setExpense(await change());
      changed?.();
    } catch (failure) {
      showToast(problemMessage(failure));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Page
      title={expense.merchant}
      back="/expenses"
      actions={
        <>
          <AskHaro kind="expense" id={expense.expense_id} />
          <Button
            small
            icon={Pencil}
            href={`/expenses/${expense.expense_id}/edit`}
          >
            {t("common.edit")}
          </Button>
        </>
      }
    >
      <div className="draft-layout">
        <div>
          {expense.images.length === 0 && (
            <Empty>{t(expense.fixed_cost_id ? "expenses.noImagePlain" : "expenses.noImage")}</Empty>
          )}
          <ImageStrip
            ids={expense.images}
            load={loadImage}
            busy={busy}
            onMove={(from, to) =>
              void changeImages(() =>
                reorderExpenseImages(expense.expense_id, {
                  image_ids: moved(expense.images, from, to),
                }),
              )
            }
            onRemove={(imageId) =>
              void changeImages(
                () => removeExpenseImage(expense.expense_id, imageId),
                () =>
                  showWithUndo(
                    t("expenses.imageRemoved"),
                    { kind: ["expense"], action: ["updated"] },
                    expense.expense_id,
                    () => void changeImages(() => getExpense(expense.expense_id)),
                  ),
              )
            }
            addOne
            onAdd={([file]) =>
              void changeImages(() => addExpenseImage(expense.expense_id, file))
            }
          />
          {expense.images.length > 0 && (
            <p className="cap mt-1.5">{t("expenses.imageNote")}</p>
          )}
        </div>
        <div className="stack">
          {expense.fixed_cost_note && (
            <Banner tone="accent" icon={Repeat}>
              <div>{expense.fixed_cost_note}</div>
              <div className="cap">{t("expenses.fixedCostHint")}</div>
              {expense.fixed_cost_id && (
                <div className="mt-2">
                  <Button small href={`/expenses/fixed/${expense.fixed_cost_id}`}>
                    {t("expenses.fixedCostLook")}
                  </Button>
                </div>
              )}
            </Banner>
          )}
          <div className="card m-0">
            <span className="stat num">{money(expense.total)}</span>
            <div className="mt-3">
              <KV>
                <KVRow label={t("expenses.form.time")}>
                  <span className="num">
                    {format.dateTime(new Date(expense.spent_at), {
                      month: "long",
                      day: "numeric",
                      weekday: "short",
                    })}{" "}
                    {timeOf(expense.spent_at)}
                  </span>
                </KVRow>
                <KVRow label={t("expenses.form.category")}>
                  {expense.category?.name ?? t("expenses.uncategorized")}
                </KVRow>
                {expense.payment_method && (
                  <KVRow label={t("expenses.form.payment")}>
                    {expense.payment_method}
                  </KVRow>
                )}
                {expense.note && (
                  <KVRow label={t("expenses.form.note")}>
                    <span className="whitespace-pre-line">{expense.note}</span>
                  </KVRow>
                )}
              </KV>
            </div>
          </div>
          {expense.items.length > 0 && (
            <Card title={t("expenses.form.items")} className="m-0">
              <table className="items-table">
                <tbody>
                  {expense.items.map((item, index) => {
                    const target =
                      item.discount_of == null
                        ? undefined
                        : expense.items[item.discount_of];
                    return (
                      <tr key={index}>
                        <td className={clsx(target && "pl-6")}>
                          {target
                            ? t("expenses.discountShort", {
                                name: target.plain_name ?? target.name,
                              })
                            : (item.plain_name ?? item.name)}
                          {item.quantity && item.quantity !== "1" && (
                            <span className="cap"> × {item.quantity}</span>
                          )}
                          {item.tax_rate && (
                            <span className="cap">
                              {" "}
                              {t("expenses.taxRateShort", {
                                rate: item.tax_rate,
                              })}
                            </span>
                          )}
                          {(item.plain_name || target) && (
                            <span className="cap block">{item.name}</span>
                          )}
                        </td>
                        <td className="num text-right">{money(item.amount)}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
              {expense.items_include_tax === false && (
                <p className="cap mt-2 px-1.5">
                  {t("expenses.itemsExcludeTax")}
                </p>
              )}
              {expense.subtotal && (
                <div className="between mt-2 px-1.5">
                  <span className="sub">{t("expenses.form.subtotal")}</span>
                  <span className="num">{money(expense.subtotal)}</span>
                </div>
              )}
              {expense.tax && (
                <div className="between px-1.5">
                  <span className="sub">{t("expenses.form.tax")}</span>
                  <span className="num">{money(expense.tax)}</span>
                </div>
              )}
            </Card>
          )}
          <div>
            <Button
              kind="danger"
              icon={Trash2}
              onClick={() =>
                confirmDialog({
                  title: t("expenses.deleteTitle"),
                  body: keepDays
                    ? t("expenses.deleteBodyDays", { days: keepDays })
                    : t("expenses.deleteBody"),
                  confirm: t("common.delete"),
                  cancel: t("common.cancel"),
                  run: async () => {
                    await deleteExpense(expense.expense_id);
                    showWithUndo(
                      t("expenses.deleted"),
                      { kind: ["expense"], action: ["deleted"] },
                      expense.expense_id,
                    );
                    router.replace("/expenses");
                  },
                })
              }
            >
              {t("expenses.delete")}
            </Button>
          </div>
        </div>
      </div>
    </Page>
  );
}

export default function ExpensePage() {
  const t = useTranslations("expenses");
  const { expenseId } = useParams<{ expenseId: string }>();
  const { data, error, loading } = useApi(
    useCallback(() => getExpense(expenseId), [expenseId]),
  );
  if (data) return <ExpenseView initial={data} />;
  return (
    <Page title={t("expense")} back="/expenses">
      {loading ? <Loading /> : <Failure message={error} />}
    </Page>
  );
}
