"use client";

// 加一条 / 改一条固定支出：是什么、每次多少（或者每次不一样，到日子问）、多久一次、从哪天起。没填的不交，免得白等；别的核对交给服务端，指出哪一项不对时标在那一项下面、
// 焦点移过去。fixedCost 是在改的那一条。
import clsx from "clsx";
import { useTranslations } from "next-intl";
import { useEffect, useRef, useState } from "react";

import type { FixedCost, FixedCostList } from "@/api/generated/model";
import type { FieldProblems } from "@/api/problem";
import { useCategories } from "@/components/expenses/useCategories";
import { Button, Failure, Field, Spinner } from "@/components/ui";

import { missingOf, placeOf, repeatChoices, type FixedCostDraft } from "./draft";

const focusProblem = (form: HTMLFormElement | null) => (form?.querySelector<HTMLElement>("label.invalid .input") ?? form)?.focus();

interface FixedCostFormProps {
  initial: FixedCostDraft;
  repeats: FixedCostList["repeats"];
  fixedCost?: FixedCost;
  busy: boolean;
  problems: FieldProblems; // 上一次交上去没成的：哪一项不对
  message: string | null; // 整体的说明
  onSave: (draft: FixedCostDraft) => void;
  cancelHref: string;
}

export function FixedCostForm({ initial, repeats, fixedCost, busy, problems, message, onSave, cancelHref }: FixedCostFormProps) {
  const t = useTranslations("fixedCosts.form");
  const common = useTranslations("common");
  const expense = useTranslations("expenses.form");
  const categories = useCategories();
  const [draft, setDraft] = useState(initial);
  const [missing, setMissing] = useState<string[]>([]);
  const box = useRef<HTMLFormElement>(null);
  const set = (change: Partial<FixedCostDraft>) => setDraft((current) => ({ ...current, ...change }));

  const stillMissing = missingOf(draft);
  const under = (place: string) => {
    if (missing.includes(place) && stillMissing.includes(place)) return t("missing");
    const found = Object.entries(problems).flatMap(([pointer, detail]) => (placeOf(pointer) === place ? [detail] : []));
    return found.length ? [...new Set(found)].join("；") : null;
  };
  const general = Object.entries(problems).flatMap(([pointer, detail]) => (placeOf(pointer) ? [] : [detail]));
  if (message && !Object.keys(problems).length) general.push(message);
  const failed = !!message || Object.keys(problems).length > 0;
  useEffect(() => {
    if (failed) focusProblem(box.current);
  }, [failed, problems, message]);

  return (
    <form
      ref={box}
      tabIndex={-1}
      className="card outline-none"
      noValidate
      onSubmit={(event) => {
        event.preventDefault();
        setMissing(stillMissing);
        if (!stillMissing.length) return onSave(draft);
        requestAnimationFrame(() => focusProblem(box.current));
      }}
    >
      <div className="stack" style={{ gap: 16 }}>
        {general.length > 0 && <Failure message={general.join("；")} />}
        <Field label={t("name")} error={under("/name")}>
          <input className="input" value={draft.name} maxLength={200} placeholder={t("namePlaceholder")} onChange={(event) => set({ name: event.target.value })} />
        </Field>
        <fieldset className="field route-choice">
          <legend>{t("amount")}</legend>
          <div className="wrap">
            {[false, true].map((varies) => (
              <label key={String(varies)} className={clsx("chip", draft.varies === varies && "on")}>
                <input type="radio" name="fixed-cost-varies" checked={draft.varies === varies} onChange={() => set({ varies })} />
                {t(varies ? "varies" : "same")}
              </label>
            ))}
          </div>
        </fieldset>
        <div className="two-fields">
          {!draft.varies && (
            <Field label={t("each")} error={under("/amount")}>
              <input className="input num" inputMode="decimal" autoComplete="off" value={draft.amount} onChange={(event) => set({ amount: event.target.value })} />
            </Field>
          )}
          <Field label={expense("currency")} error={under("/currency")}>
            <input className="input uppercase" value={draft.currency} maxLength={3} autoComplete="off" onChange={(event) => set({ currency: event.target.value })} />
          </Field>
        </div>
        <div className="two-fields">
          <Field label={t("repeat")} error={under("/rrule")}>
            <select className="input" value={draft.rrule} onChange={(event) => set({ rrule: event.target.value })}>
              {repeatChoices(repeats, fixedCost).map((choice) => (
                <option key={choice.rrule} value={choice.rrule}>
                  {choice.label}
                </option>
              ))}
            </select>
          </Field>
          <Field label={t(fixedCost?.next ? "next" : "start")} note={t(fixedCost ? "nextNote" : "startNote")} error={under("/start")}>
            <input className="input" type="date" value={draft.start} onChange={(event) => set({ start: event.target.value })} />
          </Field>
        </div>
        <Field label={expense("category")} error={under("/category")}>
          <select className="input" value={draft.category} onChange={(event) => set({ category: event.target.value })}>
            <option value="">{expense("noCategory")}</option>
            {fixedCost?.category && !categories.some((category) => category.key === fixedCost.category?.key) && <option value={fixedCost.category.key}>{fixedCost.category.name}</option>}
            {categories.map((category) => (
              <option key={category.key} value={category.key}>
                {category.name}
              </option>
            ))}
          </select>
        </Field>
        <Field label={expense("payment")} error={under("/payment_method")}>
          <input className="input" value={draft.payment} maxLength={200} placeholder={expense("optional")} onChange={(event) => set({ payment: event.target.value })} />
        </Field>
        <Field label={expense("note")} error={under("/note")}>
          <textarea className="input" style={{ minHeight: 64 }} value={draft.note} maxLength={1000} placeholder={expense("optional")} onChange={(event) => set({ note: event.target.value })} />
        </Field>
      </div>
      <div className="actions">
        <Button kind="solid" type="submit" disabled={busy}>
          {busy && <Spinner />}
          {t(fixedCost ? "save" : "add")}
        </Button>
        <Button kind="plain" href={cancelHref}>
          {common("cancel")}
        </Button>
      </div>
    </form>
  );
}
