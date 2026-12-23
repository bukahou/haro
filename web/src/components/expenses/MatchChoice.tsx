"use client";

// 这张小票可能就是先前记过的一笔（金额、日子都像），或者是哪条固定支出这一次的单据（在等他说多少的）：让主人先选，合进那一笔、答那一次，还是另记。
// 那笔已经有小票的不能合，多半是同一张又交了一次。
import { useTranslations } from "next-intl";
import Link from "next/link";

import type { Receipt, ReceiptFixedCostMatch, ReceiptMatch } from "@/api/generated/model";

export type Choice = { mergeInto: string } | { fixedCostId: string; dueOn: string } | "separate";

type Matches = Pick<Receipt, "matches" | "fixed_cost_matches">;

const fixedOf = (receipt: Matches): ReceiptFixedCostMatch[] => receipt.fixed_cost_matches ?? [];

// choicesOf 是要让主人选的几样；空的不用选
export const choicesOf = (receipt: Matches): (ReceiptMatch | ReceiptFixedCostMatch)[] => [...receipt.matches, ...fixedOf(receipt)];

// stillThere 判断选好的还在不在、还能不能选
export function stillThere(choice: Choice, receipt: Matches): boolean {
  if (choice === "separate") return true;
  if ("mergeInto" in choice) return receipt.matches.some((match) => match.expense_id === choice.mergeInto && match.can_merge);
  return fixedOf(receipt).some((match) => match.fixed_cost_id === choice.fixedCostId && match.due_on === choice.dueOn);
}

export function MatchChoice({ receipt, choice, onChoose }: { receipt: Matches; choice: Choice | null; onChoose: (choice: Choice) => void }) {
  const t = useTranslations("expenses.match");
  const picked = choice === "separate" ? null : choice;
  const fixed = fixedOf(receipt);
  const option = (key: string, on: boolean, value: Choice, title: string, body: React.ReactNode) => (
    <label key={key} className="match-option">
      <input type="radio" name="match" checked={on} onChange={() => onChoose(value)} />
      <span className="grow">
        <span className="b block">{title}</span>
        {body}
      </span>
    </label>
  );
  return (
    <fieldset className="card match-choice">
      <legend className="b">{t(!fixed.length ? "title" : receipt.matches.length ? "titleEither" : "titleFixed")}</legend>
      {fixed.map((match) =>
        option(
          `${match.fixed_cost_id}:${match.due_on}`,
          !!picked && "fixedCostId" in picked && picked.fixedCostId === match.fixed_cost_id && picked.dueOn === match.due_on,
          { fixedCostId: match.fixed_cost_id, dueOn: match.due_on },
          t("fixed", { label: match.label }),
          <span className="cap block">{t("fixedHint")}</span>,
        ),
      )}
      {receipt.matches.map((match) => {
        const which = (
          <>
            <span className="sub block">
              {[match.label, match.detail].filter(Boolean).join(" · ")}{" "}
              <Link href={`/expenses/${match.expense_id}`} className="acc underline">
                {t("see")}
              </Link>
            </span>
            <span className="cap block">{t(match.can_merge ? "intoHint" : "filed")}</span>
          </>
        );
        if (match.can_merge) return option(match.expense_id, !!picked && "mergeInto" in picked && picked.mergeInto === match.expense_id, { mergeInto: match.expense_id }, t("into"), which);
        return (
          <div key={match.expense_id} className="match-option">
            <span className="grow">
              <span className="b block">{match.note}</span>
              {which}
            </span>
          </div>
        );
      })}
      {option("separate", choice === "separate", "separate", t("separate"), null)}
    </fieldset>
  );
}
