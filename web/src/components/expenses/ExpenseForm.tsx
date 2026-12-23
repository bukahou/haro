"use client";

// 一笔账的表单：交小票读出的草稿（看不清、拿不准的标黄：整体的按字段，明细按行按格）、手记、改账共用。
// 金额都是十进制的字符串，校验交给服务端（契约 ExpenseInput）。
import clsx from "clsx";
import { Plus, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import type {
  Expense,
  ExpenseCategory,
  ExpenseDraft,
  ExpenseInput,
  ReceiptField,
  ReceiptItemField,
} from "@/api/generated/model";
import type { FieldProblems } from "@/api/problem";
import { Button, Field, FieldError } from "@/components/ui";
import { dayKeyOf, timedISO, timeOf } from "@/lib/calendarDays";

interface ItemRow {
  name: string;
  plain_name: string;
  quantity: string;
  unit_price: string;
  amount: string;
  tax_rate: string;
  discount_of?: number; // 折扣行折的是哪一行（下标）
  derived: boolean; // 金额是算出来的（草稿里的 amount_derived；改过就不再标）
  uncertain: ReceiptItemField[]; // 草稿里这一行拿不准的格（改过的那格就不再标）
}

type ItemText =
  "name" | "plain_name" | "quantity" | "unit_price" | "amount" | "tax_rate";

// 明细含不含税：选择框的三种（空 = 不知道）
type ItemsTax = "" | "included" | "excluded";
const itemsTaxOf = (value: boolean | null | undefined): ItemsTax =>
  value === true ? "included" : value === false ? "excluded" : "";

export interface ExpenseFormState {
  merchant: string;
  category: string;
  day: string; // YYYY-MM-DD（空 = 读不出来，要主人填）
  time: string;
  currency: string;
  items: ItemRow[];
  subtotal: string;
  tax: string;
  total: string;
  payment: string;
  note: string;
  itemsTax: ItemsTax;
}

const emptyItem = (): ItemRow => ({
  name: "",
  plain_name: "",
  quantity: "",
  unit_price: "",
  amount: "",
  tax_rate: "",
  derived: false,
  uncertain: [],
});

export function blankExpense(currency: string): ExpenseFormState {
  const now = new Date();
  return {
    merchant: "",
    category: "",
    day: dayKeyOf(now),
    time: timeOf(now.toISOString()),
    currency,
    items: [],
    subtotal: "",
    tax: "",
    total: "",
    payment: "",
    note: "",
    itemsTax: "",
  };
}

export function stateOfDraft(draft: ExpenseDraft): ExpenseFormState {
  return {
    merchant: draft.merchant,
    category: draft.category ?? "",
    day: draft.spent_at ? dayKeyOf(new Date(draft.spent_at)) : "",
    time: draft.spent_at ? timeOf(draft.spent_at) : "",
    currency: draft.currency,
    items: draft.items.map((item) => ({
      name: item.name,
      plain_name: item.plain_name ?? "",
      quantity: item.quantity ?? "",
      unit_price: item.unit_price ?? "",
      amount: item.amount,
      tax_rate: item.tax_rate ?? "",
      discount_of: item.discount_of,
      derived: item.amount_derived ?? false,
      uncertain: item.uncertain ?? [],
    })),
    subtotal: draft.subtotal ?? "",
    tax: draft.tax ?? "",
    total: draft.total,
    payment: draft.payment_method ?? "",
    note: draft.note ?? "",
    itemsTax: itemsTaxOf(draft.items_include_tax),
  };
}

export function stateOfExpense(expense: Expense): ExpenseFormState {
  return {
    merchant: expense.merchant,
    category: expense.category?.key ?? "",
    day: dayKeyOf(new Date(expense.spent_at)),
    time: timeOf(expense.spent_at),
    currency: expense.total.currency,
    items: expense.items.map((item) => ({
      name: item.name,
      plain_name: item.plain_name ?? "",
      quantity: item.quantity ?? "",
      unit_price: item.unit_price?.amount ?? "",
      amount: item.amount.amount,
      tax_rate: item.tax_rate ?? "",
      discount_of: item.discount_of ?? undefined,
      derived: false,
      uncertain: [],
    })),
    subtotal: expense.subtotal?.amount ?? "",
    tax: expense.tax?.amount ?? "",
    total: expense.total.amount,
    payment: expense.payment_method ?? "",
    note: expense.note ?? "",
    itemsTax: itemsTaxOf(expense.items_include_tax),
  };
}

const optional = (value: string) => (value.trim() ? value.trim() : undefined);

// filledRows 是填了东西的几行（空行不交）和它们在表格里的行号。
const filledRows = (items: ItemRow[]) =>
  items
    .map((item, index) => ({ item, index }))
    .filter(({ item }) => item.name.trim() || item.amount.trim());

// keptItems 是交出去的明细：空行不交；折扣指着的行号按去掉空行后的位置重排（指着的那行是空行时不再算折扣）。
function keptItems(items: ItemRow[]): ExpenseInput["items"] {
  const kept = filledRows(items);
  const position = new Map(kept.map(({ index }, at) => [index, at]));
  return kept.map(({ item }) => ({
    name: item.name.trim(),
    plain_name: optional(item.plain_name),
    amount: item.amount.trim(),
    quantity: optional(item.quantity),
    unit_price: optional(item.unit_price),
    tax_rate: optional(item.tax_rate),
    discount_of:
      item.discount_of === undefined
        ? undefined
        : position.get(item.discount_of),
  }));
}

export function inputOf(state: ExpenseFormState): ExpenseInput {
  return {
    merchant: state.merchant.trim(),
    spent_at: timedISO(state.day, state.time || "12:00"),
    currency: state.currency.trim().toUpperCase(),
    items: keptItems(state.items),
    items_include_tax:
      state.itemsTax === "" ? undefined : state.itemsTax === "included",
    subtotal: optional(state.subtotal),
    tax: optional(state.tax),
    total: state.total.trim(),
    payment_method: optional(state.payment),
    category: optional(state.category),
    note: optional(state.note),
  };
}

// problemsInTable 把服务端说的「第几行」（空行没交，按交过去的数）换回表格里的行号。
function problemsInTable(
  reported: FieldProblems,
  items: ItemRow[],
): FieldProblems {
  const rows = filledRows(items);
  return Object.fromEntries(
    Object.entries(reported).map(([where, detail]) => [
      where.replace(
        /^\/items\/(\d+)\//,
        (_, sent: string) =>
          `/items/${rows[Number(sent)]?.index ?? Number(sent)}/`,
      ),
      detail,
    ]),
  );
}

export function ExpenseForm({
  initial,
  uncertain = [],
  categories,
  busy,
  problems: reported = {},
  submitLabel,
  blocked,
  onSubmit,
  secondary,
}: {
  initial: ExpenseFormState;
  uncertain?: ReceiptField[];
  categories: ExpenseCategory[];
  busy: boolean;
  problems?: FieldProblems; // 服务端指出哪一项不对时，说明显示在那一项下面
  submitLabel: string;
  blocked?: string; // 还不能交的原因（例如要先选是不是同一笔），写在按钮旁边
  onSubmit: (input: ExpenseInput) => void;
  secondary?: React.ReactNode;
}) {
  const t = useTranslations("expenses.form");
  const [state, setState] = useState(initial);
  const problems = problemsInTable(reported, state.items);
  const set = (change: Partial<ExpenseFormState>) =>
    setState((current) => ({ ...current, ...change }));
  const setItem = (index: number, change: Partial<ItemRow>) =>
    set({
      items: state.items.map((item, at) =>
        at === index ? { ...item, ...change } : item,
      ),
    });
  // 删一行：后面的折扣行号跟着往前挪；折的正是这一行的，不再算折扣
  const removeItem = (index: number) =>
    set({
      items: state.items
        .filter((_, at) => at !== index)
        .map((item) => {
          if (item.discount_of === undefined) return item;
          if (item.discount_of === index)
            return { ...item, discount_of: undefined };
          return item.discount_of > index
            ? { ...item, discount_of: item.discount_of - 1 }
            : item;
        }),
    });
  const unsure = (field: ReceiptField) => uncertain.includes(field);
  const label = (text: string, field?: ReceiptField) => (
    <>
      {text}
      {field && unsure(field) && (
        <span className="wrn text-xs"> · {t("unsure")}</span>
      )}
    </>
  );
  // 有名称、没有金额的几行：读不出又算不出来的，要主人填
  const missing = filledRows(state.items).filter(
    ({ item }) => !item.amount.trim(),
  );
  const ready =
    !missing.length &&
    state.merchant.trim() &&
    state.day &&
    state.total.trim() &&
    state.currency.trim().length === 3;
  // 一格：服务端说不对的标红；草稿里这一行这一格拿不准的标黄，改过就不再标（通俗名跟着名称）
  const itemField = (
    index: number,
    key: ItemText,
    placeholder: string,
    numeric?: boolean,
    label = placeholder,
  ) => {
    const row = state.items[index];
    const flagged: ReceiptItemField = key === "plain_name" ? "name" : key;
    return (
      <input
        className={clsx(
          "input",
          numeric && "num",
          (row.uncertain.includes(flagged) ||
            (key === "amount" && missing.some((gap) => gap.index === index))) &&
            "uncertain",
          problems[`/items/${index}/${key}`] && "invalid",
        )}
        value={row[key]}
        placeholder={placeholder}
        aria-label={label}
        aria-invalid={Boolean(problems[`/items/${index}/${key}`])}
        onChange={(event) =>
          setItem(index, {
            [key]: event.target.value,
            derived: key === "amount" ? false : row.derived,
            uncertain: row.uncertain.filter((field) => field !== flagged),
          })
        }
      />
    );
  };
  const rowName = (index: number) =>
    state.items[index]?.plain_name.trim() ||
    state.items[index]?.name.trim() ||
    "";
  // 明细里哪几格不对：第几行、哪一列、说明（格子本身标红）
  const columns: Record<string, string> = {
    name: t("itemName"),
    plain_name: t("plainName"),
    quantity: t("quantity"),
    unit_price: t("unitPrice"),
    amount: t("amount"),
    tax_rate: t("taxRate"),
    discount_of: t("discountColumn"),
  };
  const itemProblems = Object.entries(problems).flatMap(([where, detail]) => {
    const cell = /^\/items\/(\d+)\/(\w+)$/.exec(where);
    if (cell)
      return [
        t("itemProblem", {
          row: Number(cell[1]) + 1,
          column: columns[cell[2]] ?? cell[2],
          detail,
        }),
      ];
    return where === "/items" ? [detail] : [];
  });
  return (
    <form
      className="stack"
      style={{ gap: 14 }}
      onSubmit={(event) => {
        event.preventDefault();
        if (ready && !blocked) onSubmit(inputOf(state));
      }}
    >
      <div className="form-grid">
        <Field
          label={label(t("merchant"), "merchant")}
          error={problems["/merchant"]}
        >
          <input
            className={clsx("input", unsure("merchant") && "uncertain")}
            value={state.merchant}
            maxLength={200}
            onChange={(event) => set({ merchant: event.target.value })}
          />
        </Field>
        <Field label={t("category")} error={problems["/category"]}>
          <select
            className="input"
            value={state.category}
            onChange={(event) => set({ category: event.target.value })}
          >
            <option value="">{t("noCategory")}</option>
            {categories.map((category) => (
              <option key={category.key} value={category.key}>
                {category.name}
              </option>
            ))}
          </select>
        </Field>
        <Field
          label={label(t("date"), "spent_at")}
          error={problems["/spent_at"]}
        >
          <input
            className={clsx("input", unsure("spent_at") && "uncertain")}
            type="date"
            value={state.day}
            onChange={(event) => set({ day: event.target.value })}
          />
        </Field>
        <Field label={label(t("time"), "spent_at")}>
          <input
            className={clsx("input", unsure("spent_at") && "uncertain")}
            type="time"
            value={state.time}
            onChange={(event) => set({ time: event.target.value })}
          />
        </Field>
      </div>
      <div className="field">
        <span>{label(t("items"), "items")}</span>
        <table className="items-table">
          <thead>
            <tr>
              <th style={{ width: "40%" }}>{t("itemName")}</th>
              <th>{t("quantity")}</th>
              <th>{t("unitPrice")}</th>
              <th>{t("amount")}</th>
              <th>{t("taxRate")}</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {state.items.map((item, index) => (
              <tr key={index}>
                <td>
                  {itemField(index, "plain_name", t("plainName"))}
                  {itemField(index, "name", t("itemName"))}
                  {item.discount_of !== undefined && (
                    <span className="cap block">
                      {t("discountOf", {
                        row: item.discount_of + 1,
                        name: rowName(item.discount_of),
                      })}
                    </span>
                  )}
                </td>
                <td>{itemField(index, "quantity", t("quantity"), true)}</td>
                <td>{itemField(index, "unit_price", t("unitPrice"), true)}</td>
                <td>
                  {itemField(
                    index,
                    "amount",
                    item.name.trim() ? t("amountMissing") : t("amount"),
                    true,
                    t("amount"),
                  )}
                  {item.derived && (
                    <span className="wrn cap block" title={t("derivedHint")}>
                      {t("derived")}
                    </span>
                  )}
                </td>
                <td>{itemField(index, "tax_rate", t("taxRate"), true)}</td>
                <td>
                  <button
                    type="button"
                    className="icon-btn mut"
                    onClick={() => removeItem(index)}
                    aria-label={t("removeItem")}
                  >
                    <X size={16} />
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {missing.length > 0 && (
          <p className="wrn text-sm">
            {t("missingAmount", {
              rows: missing.map(({ index }) => index + 1).join("、"),
            })}
          </p>
        )}
        {itemProblems.map((message) => (
          <FieldError key={message} message={message} />
        ))}
        <div>
          <Button
            small
            kind="plain"
            icon={Plus}
            onClick={() => set({ items: [...state.items, emptyItem()] })}
          >
            {t("addItem")}
          </Button>
        </div>
      </div>
      <div className="form-grid">
        <Field
          label={label(t("subtotal"), "subtotal")}
          error={problems["/subtotal"]}
        >
          <input
            className={clsx("input num", unsure("subtotal") && "uncertain")}
            value={state.subtotal}
            inputMode="decimal"
            onChange={(event) => set({ subtotal: event.target.value })}
          />
        </Field>
        <Field label={label(t("tax"), "tax")} error={problems["/tax"]}>
          <input
            className={clsx("input num", unsure("tax") && "uncertain")}
            value={state.tax}
            inputMode="decimal"
            onChange={(event) => set({ tax: event.target.value })}
          />
        </Field>
        <Field label={label(t("total"), "total")} error={problems["/total"]}>
          <input
            className={clsx("input num", unsure("total") && "uncertain")}
            value={state.total}
            inputMode="decimal"
            onChange={(event) => set({ total: event.target.value })}
          />
        </Field>
        <Field label={t("itemsTax")} error={problems["/items_include_tax"]}>
          <select
            className="input"
            value={state.itemsTax}
            onChange={(event) =>
              set({ itemsTax: event.target.value as ItemsTax })
            }
          >
            <option value="">{t("itemsTaxUnknown")}</option>
            <option value="excluded">{t("itemsTaxExcluded")}</option>
            <option value="included">{t("itemsTaxIncluded")}</option>
          </select>
        </Field>
        <Field
          label={label(t("currency"), "currency")}
          error={problems["/currency"]}
        >
          <input
            className={clsx(
              "input uppercase",
              unsure("currency") && "uncertain",
            )}
            value={state.currency}
            maxLength={3}
            onChange={(event) => set({ currency: event.target.value })}
          />
        </Field>
        <Field
          label={label(t("payment"), "payment_method")}
          error={problems["/payment_method"]}
        >
          <input
            className={clsx("input", unsure("payment_method") && "uncertain")}
            value={state.payment}
            maxLength={200}
            placeholder={t("paymentPlaceholder")}
            onChange={(event) => set({ payment: event.target.value })}
          />
        </Field>
      </div>
      <Field label={t("note")} error={problems["/note"]}>
        <textarea
          className="input"
          rows={Math.min(Math.max(state.note.split("\n").length, 2), 8)}
          value={state.note}
          maxLength={1000}
          placeholder={t("optional")}
          onChange={(event) => set({ note: event.target.value })}
        />
      </Field>
      <div className="actions">
        <Button kind="solid" type="submit" disabled={busy || !ready || !!blocked}>
          {submitLabel}
        </Button>
        {secondary}
        {blocked && <span className="cap">{blocked}</span>}
      </div>
    </form>
  );
}
