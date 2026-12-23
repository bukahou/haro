"use client";

// 这张小票可能就是先前记过的一笔（金额、日子都像）：让主人先选，合进那一笔，还是另记。那笔已经有小票的不能合，多半是同一张又交了一次。
import { useTranslations } from "next-intl";
import Link from "next/link";

import type { ReceiptMatch } from "@/api/generated/model";

export type Choice = { mergeInto: string } | "separate";

export function MatchChoice({ matches, choice, onChoose }: { matches: ReceiptMatch[]; choice: Choice | null; onChoose: (choice: Choice) => void }) {
  const t = useTranslations("expenses.match");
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
      <legend className="b">{t("title")}</legend>
      {matches.map((match) => {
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
        if (match.can_merge) return option(match.expense_id, choice !== "separate" && choice?.mergeInto === match.expense_id, { mergeInto: match.expense_id }, t("into"), which);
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
