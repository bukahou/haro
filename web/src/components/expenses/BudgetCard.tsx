"use client";

// 每月总额：定、改、去掉；这个月用了多少是服务端算好、写好的（看以前的月份时没有）。币种是账号的默认货币。
import { useTranslations } from "next-intl";
import { useState } from "react";

import { getExpenseSettings, updateExpenseSettings } from "@/api/generated/expenses/expenses";
import type { ExpenseBudget } from "@/api/generated/model";
import { fieldProblemsOf, onlyFieldMessage, problemMessage } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { Bar, Button, Card, Failure, FieldError, Spinner } from "@/components/ui";
import { useMoneyFormat } from "@/lib/format";
import { plainAmount } from "@/lib/plainAmount";
import { useApi } from "@/lib/useApi";

const loadSettings = () => getExpenseSettings();

export function BudgetCard({ budget, currency, onChanged }: { budget: ExpenseBudget | null; currency: string; onChanged: () => void }) {
  const t = useTranslations("expenses.budget");
  const common = useTranslations("common");
  const money = useMoneyFormat();
  const { data, error, reload } = useApi(loadSettings, { live: true });
  const [amount, setAmount] = useState<string | null>(null); // 在改：框里的字；null = 没在改
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string | null>(null);
  const total = data?.monthly_total;
  const save = async (next: string | null) => {
    setBusy(true);
    setProblem(null);
    try {
      await updateExpenseSettings(next === null ? { clear_monthly_total: true } : { monthly_total: { amount: next, currency } });
      setAmount(null);
      await reload();
      onChanged();
      showToast(t(next === null ? "cleared" : "set"));
    } catch (failure) {
      setProblem(onlyFieldMessage(problemMessage(failure), fieldProblemsOf(failure)));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Card title={t("title")}>
      <Failure message={error} />
      {budget ? (
        <div className="stack" style={{ gap: 8 }}>
          <Bar ratio={budget.share} warn={budget.share >= 1} />
          <div className="whitespace-pre-line">{budget.note}</div>
        </div>
      ) : (
        data && <div className={total ? undefined : "sub"}>{total ? t("limit", { amount: money(total) }) : t("none")}</div>
      )}
      {data && amount === null && (
        <div className="card-acts mt-2">
          <Button small disabled={busy} onClick={() => setAmount(total?.amount ?? "")}>
            {total ? common("edit") : t("setOne")}
          </Button>
          {total && (
            <Button small kind="plain" disabled={busy} onClick={() => void save(null)}>
              {busy && <Spinner />}
              {t("clear")}
            </Button>
          )}
        </div>
      )}
      {amount !== null && (
        <form
          className="ask-form mt-2"
          noValidate
          onSubmit={(event) => {
            event.preventDefault();
            if (!plainAmount(amount)) return setProblem(t("missing"));
            void save(plainAmount(amount));
          }}
        >
          <div className="card-acts">
            <label className="money-input">
              <span aria-hidden>{currency}</span>
              <input
                className="input num"
                inputMode="decimal"
                autoComplete="off"
                autoFocus
                aria-label={t("amount", { currency })}
                aria-invalid={!!problem}
                value={amount}
                onChange={(event) => {
                  setAmount(event.target.value);
                  setProblem(null);
                }}
              />
            </label>
            <Button small kind="solid" type="submit" disabled={busy}>
              {busy && <Spinner />}
              {common("save")}
            </Button>
            <Button small kind="plain" onClick={() => setAmount(null)}>
              {common("cancel")}
            </Button>
          </div>
        </form>
      )}
      <FieldError message={problem} />
      <p className="cap mt-2">{t("hint")}</p>
    </Card>
  );
}
