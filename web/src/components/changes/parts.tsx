"use client";

// 改动卡片和确认卡片共用的几块：很长的字、改了哪几项（旧的 → 新的）、点了按钮没顺利做完的说明。
import { ArrowRight } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import { Button } from "@/components/ui";
import type { StepTrouble } from "@/stores/changes";

// 多长以后先只给前几行（记住的一条、备注可以有几百字，几张卡片叠着看不过来）
const longTextChars = 90;

export function LongText({ text }: { text: string }) {
  const t = useTranslations("changes");
  const [open, setOpen] = useState(false);
  if ([...text].length <= longTextChars) return text;
  return (
    <>
      <span className={open ? undefined : "long-text"}>{text}</span>
      <button type="button" className="more" onClick={() => setOpen(!open)} aria-expanded={open}>
        {t(open ? "less" : "more")}
      </button>
    </>
  );
}

export function FieldChanges({ fields }: { fields: { label: string; before?: string | null; after?: string | null }[] }) {
  const t = useTranslations("changes");
  if (!fields.length) return null;
  return (
    <dl className="field-changes">
      {fields.map((field, index) => (
        <div key={index}>
          <dt>{field.label}</dt>
          <dd>
            <span className={field.before == null ? "mut" : "was"}>{field.before == null ? t("fieldEmpty") : <LongText text={field.before} />}</span>
            <ArrowRight size={14} aria-label={t("changedTo")} />
            <span>{field.after == null ? t("fieldRemoved") : <LongText text={field.after} />}</span>
          </dd>
        </div>
      ))}
    </dl>
  );
}

// StepNote 是没做成的说明。said：卡片上别处已经写着的话，一样的不再写一遍；onRecheck：不知道做成没有时，再读一次看看
export function StepNote({ trouble, said = [], onRecheck }: { trouble: StepTrouble | undefined; said?: (string | null | undefined)[]; onRecheck: () => void }) {
  const t = useTranslations("changes.trouble");
  if (!trouble || (trouble.kind === "problem" && said.includes(trouble.message))) return null;
  return (
    <div className="step-note" role="alert">
      <span>{trouble.kind === "problem" ? trouble.message : t(trouble.kind)}</span>
      {trouble.kind === "unsure" && (
        <Button small kind="plain" onClick={onRecheck}>
          {t("recheck")}
        </Button>
      )}
    </div>
  );
}
