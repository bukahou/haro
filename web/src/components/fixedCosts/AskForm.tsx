"use client";

// 答一次「这次多少」：当场填数，或者说这次没有。「等你处理」、固定支出那一页、那一条的详情用的是同一个。
// 答的时候带着是哪一次（dueOn）：清单放久了、别处已经答过了的，服务端说明白，不会记到下一次上。
import { useTranslations } from "next-intl";
import { useState } from "react";

import { onlyFieldMessage } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { Button, FieldError, Spinner } from "@/components/ui";
import { plainAmount } from "@/lib/plainAmount";
import { askKey, useFixedCosts, type Answer } from "@/stores/fixedCosts";

export interface AskFormProps {
  fixedCostId: string;
  dueOn: string;
  what: string; // 是什么、哪一次：念给看不见的人
  currency: string;
  symbol: string;
  early?: boolean; // 还没到日子：先记着这个数，到那天照它记
  onAnswered?: () => void;
}

export function AskForm({ fixedCostId, dueOn, what, currency, symbol, early, onAnswered }: AskFormProps) {
  const t = useTranslations("fixedCosts.ask");
  const [amount, setAmount] = useState("");
  const [problem, setProblem] = useState<string | null>(null);
  const acting = useFixedCosts((state) => state.acting[askKey(fixedCostId, dueOn)] ?? false);
  const send = async (answer: Answer, said: string) => {
    setProblem(null);
    const outcome = await useFixedCosts.getState().answer(fixedCostId, dueOn, answer);
    if (outcome.message !== undefined && outcome.moved) return showToast(outcome.message); // 这一行多半跟着不见了：不能让他以为刚填的数记上了
    if (outcome.message !== undefined) return setProblem(onlyFieldMessage(outcome.message, outcome.problems) || null);
    showToast(said);
    onAnswered?.();
  };
  return (
    <form
      className="ask-form"
      noValidate
      onSubmit={(event) => {
        event.preventDefault();
        if (!plainAmount(amount)) return setProblem(t("missing"));
        void send({ amount: { amount: plainAmount(amount), currency } }, t(early ? "saidEarly" : "recorded"));
      }}
    >
      <div className="card-acts">
        <label className="money-input">
          <span aria-hidden>{symbol}</span>
          <input
            className="input num"
            inputMode="decimal"
            autoComplete="off"
            aria-label={t("amount", { what, currency })}
            aria-invalid={!!problem}
            value={amount}
            onChange={(event) => {
              setAmount(event.target.value);
              setProblem(null);
            }}
          />
        </label>
        <Button small kind="solid" type="submit" disabled={acting}>
          {acting && <Spinner />}
          {t(early ? "say" : "record")}
        </Button>
        <Button small kind="plain" disabled={acting} onClick={() => void send({ skip: true }, t(early ? "skippedEarly" : "skipped"))}>
          {t(early ? "noneEarly" : "none")}
        </Button>
      </div>
      <FieldError message={problem} />
    </form>
  );
}
